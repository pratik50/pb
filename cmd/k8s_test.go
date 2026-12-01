package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/parseablehq/pb/pkg/config"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestK8sSetupMapsMetrics(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/prism/v1/home":
			_, _ = w.Write([]byte(`{"datasets":[{"title":"pai-logs","datasetType":"logs"},{"title":"pai-metrics","datasetType":"metrics"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	conf := &config.Config{
		DefaultProfile: "prod",
		Profiles: map[string]config.Profile{
			"prod": {URL: server.URL, Username: "admin", Password: "admin"},
		},
	}
	if err := config.WriteConfigToFile(conf); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{}
	command.Flags().String("context", "production", "")
	command.Flags().String("profile", "", "")
	command.Flags().String("metrics-dataset", "pai-metrics", "")
	command.Flags().String("cluster-name", "", "")
	command.SetOut(&bytes.Buffer{})
	if err := runK8sSetup(command, nil); err != nil {
		t.Fatal(err)
	}
	saved, err := config.ReadConfigFromFile()
	if err != nil {
		t.Fatal(err)
	}
	mapping := saved.K8sContexts["production"]
	if mapping.Profile != "prod" || mapping.MetricsDataset != "pai-metrics" || len(saved.K8sContexts) != 1 {
		t.Fatalf("unexpected context mapping: %+v", saved.K8sContexts)
	}
	if err := command.Flags().Set("metrics-dataset", "pai-logs"); err != nil {
		t.Fatal(err)
	}
	if err := runK8sSetup(command, nil); err == nil || errorDetails(err).Code != ErrorNotFound {
		t.Fatalf("expected wrong-type dataset error, got %v", err)
	}
	for flag, value := range map[string]string{"context": "staging", "metrics-dataset": "pai-metrics"} {
		if err := command.Flags().Set(flag, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := runK8sSetup(command, nil); err != nil {
		t.Fatalf("setup metrics dataset: %v", err)
	}
	staging, err := config.ReadConfigFromFile()
	if err != nil || staging.K8sContexts["staging"].MetricsDataset != "pai-metrics" {
		t.Fatalf("unexpected staging mapping: %+v (%v)", staging.K8sContexts, err)
	}
	podCommand := &cobra.Command{}
	podCommand.Flags().String("context", "production", "")
	podCommand.Flags().String("namespace", "shop", "")
	podCommand.Flags().String("from", "15m", "")
	podCommand.Flags().Bool("interactive", false, "")
	if err := runK8sPod(podCommand, []string{"payment-123"}); err == nil || errorDetails(err).Code != ErrorInvalidInput {
		t.Fatalf("pod dashboard should require -i and a terminal, got %v", err)
	}
}

func TestK8sSetupPreservesRefreshedCloudTokens(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	oldAuthToken := config.CloudOrchestratorAuthToken
	config.CloudOrchestratorAuthToken = "orchestrator-auth-token"
	t.Cleanup(func() { config.CloudOrchestratorAuthToken = oldAuthToken })

	workspaceCalls, refreshCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/prism/v1/home":
			workspaceCalls++
			cookie, err := r.Cookie("session")
			if err != nil || cookie.Value != "new-session" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"datasets":[{"title":"pai-metrics","datasetType":"metrics"}]}`))
		case "/api/v1/cli/oauth/token":
			refreshCalls++
			_, _ = w.Write([]byte(`{"access_token":"new-session","refresh_token":"new-refresh"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	profile := config.Profile{
		URL: server.URL, Cloud: true, SessionToken: "old-session", RefreshToken: "old-refresh",
		TenantID: "tenant", WorkspaceID: "workspace", OrchestratorURL: server.URL,
	}
	if err := config.WriteConfigToFile(&config.Config{
		DefaultProfile: "cloud", Profiles: map[string]config.Profile{"cloud": profile},
	}); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{}
	command.Flags().String("context", "production", "")
	command.Flags().String("profile", "", "")
	command.Flags().String("metrics-dataset", "pai-metrics", "")
	command.Flags().String("cluster-name", "", "")
	command.SetOut(&bytes.Buffer{})
	if err := runK8sSetup(command, nil); err != nil {
		t.Fatal(err)
	}
	saved, err := config.ReadConfigFromFile()
	if err != nil {
		t.Fatal(err)
	}
	if got := saved.Profiles["cloud"]; got.SessionToken != "new-session" || got.RefreshToken != "new-refresh" {
		t.Fatalf("setup overwrote refreshed Cloud tokens: %+v", got)
	}
	if got := saved.K8sContexts["production"]; got.Profile != "cloud" || got.MetricsDataset != "pai-metrics" {
		t.Fatalf("unexpected context mapping: %+v", got)
	}
	if workspaceCalls != 2 || refreshCalls != 1 {
		t.Fatalf("workspace calls=%d, refresh calls=%d", workspaceCalls, refreshCalls)
	}
}

func TestK8sPodMetricsQueryAndViewWithoutLogs(t *testing.T) {
	var receivedQuery, receivedStream string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prometheus/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		receivedQuery = r.URL.Query().Get("query")
		receivedStream = r.URL.Query().Get("stream")
		if got := r.URL.Query().Get("step"); got != "30" {
			t.Errorf("1h metric step = %q, want 30s sample resolution", got)
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"pod"},"values":[[1795080000,"104857600"],[1795080060,"209715200"]]}]}}`))
	}))
	defer server.Close()
	request := k8sPodRequest{
		Profile: config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping: config.K8sContext{Profile: "prod", MetricsDataset: "metrics", ClusterName: "cluster-a"},
		Context: "production", Namespace: "shop", Pod: "payment-123", From: "1h",
	}
	metric, err := fetchK8sPodUsageMetric(request, "k8s.pod.memory.usage")
	if err != nil {
		t.Fatal(err)
	}
	if receivedStream != "metrics" || !strings.HasPrefix(receivedQuery, "avg(") || !strings.Contains(receivedQuery, `"k8s.pod.name"="payment-123"`) || !strings.Contains(receivedQuery, `"k8s.namespace.name"="shop"`) || !strings.Contains(receivedQuery, `"k8s.cluster.name"="cluster-a"`) {
		t.Fatalf("unexpected metrics request: stream=%q query=%q", receivedStream, receivedQuery)
	}
	if metric.latest != 209715200 || len(metric.values) != 2 {
		t.Fatalf("unexpected metric: %+v", metric)
	}
	if metric.query != receivedQuery {
		t.Fatalf("stored query = %q, want executed query %q", metric.query, receivedQuery)
	}
	model := newK8sPodModel(request)
	model.loading, model.memory = false, metric
	model.width = 80
	view := model.View()
	for _, fragment := range []string{"MEMORY", "MiB", "PB  /  KUBERNETES  /  POD"} {
		if !strings.Contains(view, fragment) {
			t.Errorf("view missing %q: %q", fragment, view)
		}
	}
	model.scroll = 100
	if strings.Contains(model.View(), "Selected event:") || strings.Contains(model.View(), "Requests/s") {
		t.Errorf("empty sections should be hidden: %q", model.View())
	}
	opened, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	model = opened.(k8sPodModel)
	model.height = 80
	if !model.showQueries || !strings.Contains(model.View(), "PROMQL") || len(k8sPodQueries(model)) != 1 || k8sPodQueries(model)[0].query != receivedQuery {
		t.Fatal("dashboard should show the executed memory query below its chart")
	}
	if _, copyCmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}); copyCmd == nil {
		t.Fatal("y should copy the selected complete query")
	}
	for _, line := range strings.Split(model.View(), "\n") {
		if lipgloss.Width(line) > model.width {
			t.Fatalf("dashboard line exceeds terminal width: %q", line)
		}
	}
	model.width = 180
	for _, line := range strings.Split(model.View(), "\n") {
		if lipgloss.Width(line) > model.width {
			t.Fatalf("wide dashboard line exceeds terminal width: %q", line)
		}
	}
	closed, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	if cmd != nil || closed.(k8sPodModel).showQueries || strings.Contains(closed.(k8sPodModel).View(), "PROMQL") {
		t.Fatal("v should hide the inline PromQL panels")
	}
}

func TestK8sPromQLPanelsKeepCompleteQueries(t *testing.T) {
	query := `sum by (k8s.pod.name) (k8s.pod.cpu.usage{k8s.namespace.name="podinfo",k8s.pod.name=~"podinfo-[^-]+-[a-z0-9]{5}"})`
	wrapped := wrapK8sPromQL(query, 101)
	if strings.Join(wrapped, "") != query {
		t.Fatalf("wrapped query changed PromQL: %q", wrapped)
	}
	if !strings.Contains(strings.Join(wrapped, "\n"), `k8s.pod.name=~"podinfo-[^-]+-[a-z0-9]{5}"`) {
		t.Fatalf("regex label was broken across lines: %q", wrapped)
	}
	items := []k8sPromQLItem{{label: "CPU usage", query: query}, {label: "CPU request", query: "sum(cpu_request)"}}
	panel := appendK8sPromQLPanels("chart", 105, items, 0, "CPU usage")
	if strings.Contains(panel, "CPU request") || !strings.Contains(panel, "PROMQL  /  CPU usage") {
		t.Fatalf("chart showed another reading's query: %q", panel)
	}
	for _, line := range strings.Split(panel, "\n") {
		if got := lipgloss.Width(line); got > 105 {
			t.Fatalf("query panel exceeds width: %d columns: %q", got, line)
		}
	}
	metric := k8sPodMetric{values: []float64{1}, times: []time.Time{time.Now()}, latest: 1, at: time.Now(), windowEnd: time.Now()}
	chart := podChart("CPU", metric, "podinfo-0", "10m", time.Now(), 105, true, time.UTC)
	attached := appendK8sPromQLPanels(chart, 105, items, 0, "CPU usage")
	chartLines := strings.Split(chart, "\n")
	panelLines := strings.Split(attached, "\n")
	if got, want := lipgloss.Width(panelLines[len(chartLines)]), lipgloss.Width(chartLines[0]); got != want {
		t.Fatalf("query box width = %d, chart width = %d", got, want)
	}
}

func TestK8sPromQLTabSelectsQueryForCopy(t *testing.T) {
	at := time.Now()
	model := newK8sPodModel(k8sPodRequest{From: "10m"})
	model.cpu = k8sPodMetric{at: at, query: "avg(cpu)"}
	model.memory = k8sPodMetric{at: at, query: "avg(memory)"}
	model.showQueries = true
	changed, _ := model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = changed.(k8sPodModel)
	if selected := selectedK8sPromQL(k8sPodQueries(model), model.querySelection); selected.query != "avg(memory)" {
		t.Fatalf("Tab selected the wrong query: %+v", selected)
	}
	if _, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}); cmd == nil {
		t.Fatal("y should copy the selected query")
	}
	if _, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'P'}}); cmd == nil {
		t.Fatal("Shift+P should open the selected query in the PromQL editor")
	}
	model.showQueries = false
	if _, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'P'}}); cmd != nil {
		t.Fatal("Shift+P should require the PromQL panel to be open")
	}
}

func TestK8sMetricWindowAndStep(t *testing.T) {
	for _, test := range []struct {
		span string
		step int
	}{{"10m", 30}, {"30m", 30}, {"1h", 30}, {"5h", 60}, {"24h", 240}} {
		start, end, err := k8sMetricWindow(test.span)
		if err != nil {
			t.Fatal(err)
		}
		if got := k8sMetricStep(start, end); got != test.step {
			t.Errorf("%s step = %ds, want %ds", test.span, got, test.step)
		}
		if end.Unix()%30 != 0 || end.Sub(start) <= 0 {
			t.Errorf("%s window is not aligned: %s to %s", test.span, start, end)
		}
	}
}

func TestK8sPodDashboardRangesAndScrolling(t *testing.T) {
	model := newK8sPodModel(k8sPodRequest{From: "10m"})
	model.loading = false
	model.height = 18
	model.width = 80
	model.memory = k8sPodMetric{values: []float64{1, 2}, latest: 2, at: time.Now()}
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	if cmd == nil || updated.(k8sPodModel).request.From != "24h" {
		t.Fatal("5 should load the 24h range")
	}
	next, _ := model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = next.(k8sPodModel)
	if model.scroll != 1 {
		t.Fatal("down should scroll the metrics dashboard")
	}
}

func TestK8sPodDashboardIgnoresOlderLoad(t *testing.T) {
	model := newK8sPodModel(k8sPodRequest{From: "10m"})
	changed, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	model = changed.(k8sPodModel)
	if model.loadID != 2 || model.request.From != "30m" {
		t.Fatalf("range change did not start a new load: %+v", model)
	}
	changed, _ = model.Update(k8sPodLoadedMsg{loadID: 1, cpu: k8sPodMetric{latest: 1}})
	model = changed.(k8sPodModel)
	if !model.loading || model.cpu.latest != 0 {
		t.Fatal("older pod result was accepted while newer load was pending")
	}
	changed, _ = model.Update(k8sPodLoadedMsg{loadID: 2, cpu: k8sPodMetric{latest: 2}})
	model = changed.(k8sPodModel)
	if model.loading || model.cpu.latest != 2 {
		t.Fatal("current pod result was not accepted")
	}
}

func TestK8sPodFooterStaysAtBottom(t *testing.T) {
	model := newK8sPodModel(k8sPodRequest{Namespace: "shop", Pod: "payment-123", Context: "dev", Mapping: config.K8sContext{Profile: "local"}, From: "1h"})
	model.loading, model.width, model.height = false, 100, 20
	model.updatedAt = time.Date(2026, time.November, 30, 6, 4, 12, 0, time.UTC)
	view := model.View()
	lines := strings.Split(view, "\n")
	if !strings.Contains(lines[0], "PB  /  KUBERNETES  /  POD") ||
		!strings.Contains(lines[1], "namespace shop") || !strings.Contains(lines[1], "profile local") ||
		!strings.Contains(lines[2], "pod payment-123") || !strings.Contains(lines[2], "context dev") ||
		!strings.Contains(lines[3], "Updated 06:04:12 AM UTC   ·   auto refresh 15s") {
		t.Fatalf("pod header should match workload layout: %q", lines[:4])
	}
	if len(lines) != model.height || !strings.Contains(lines[len(lines)-1], "q back") {
		t.Fatalf("footer should be on the last terminal row: %q", view)
	}
	for _, line := range lines {
		if got := lipgloss.Width(line); got > model.width {
			t.Fatalf("pod dashboard line is %d columns wide: %q", got, line)
		}
	}
}

func TestK8sDashboardsToggleDisplayedTimezone(t *testing.T) {
	end := time.Date(2026, time.November, 30, 6, 4, 0, 0, time.UTC)
	updatedAt := end.Add(12 * time.Second)
	metric := k8sPodMetric{
		values:    []float64{1, 2},
		times:     []time.Time{end.Add(-5 * time.Minute), end},
		latest:    2,
		at:        end,
		windowEnd: end,
	}
	key := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'T'}}
	pod := newK8sPodModel(k8sPodRequest{Namespace: "shop", Pod: "payment-0", From: "10m"})
	pod.loading, pod.width, pod.height, pod.cpu, pod.updatedAt = false, 100, 50, metric, updatedAt
	if view := pod.View(); !strings.Contains(view, "Updated 06:04:12 AM UTC") || !strings.Contains(view, "05:54 AM  →  06:04 AM  (10m) UTC") {
		t.Fatalf("pod dashboard did not start in UTC: %q", view)
	}
	changed, cmd := pod.Update(key)
	pod = changed.(k8sPodModel)
	if cmd != nil || !pod.showIST || !strings.Contains(pod.View(), "Updated 11:34:12 AM IST") || !strings.Contains(pod.View(), "11:24 AM  →  11:34 AM  (10m) IST") {
		t.Fatal("pod dashboard did not switch its header and chart to IST")
	}
	workload := newK8sDeploymentModel(k8sDeploymentRequest{Namespace: "shop", Deployment: "payment", From: "10m"})
	workload.loading, workload.width, workload.height = false, 100, 50
	workload.data = k8sDeploymentData{cpu: map[string]k8sPodMetric{"payment-0": metric}, updatedAt: updatedAt}
	changed, cmd = workload.Update(key)
	workload = changed.(k8sDeploymentModel)
	if cmd != nil || !workload.showIST || !strings.Contains(workload.View(), "Updated 11:34:12 AM IST") || !strings.Contains(workload.View(), "11:24 AM  →  11:34 AM  (10m) IST") {
		t.Fatal("workload dashboard did not switch its header and chart to IST")
	}
	changed, _ = workload.Update(key)
	if changed.(k8sDeploymentModel).showIST {
		t.Fatal("second Shift+T should restore UTC")
	}
}

func TestK8sDashboardUsesTwelveHourTime(t *testing.T) {
	end := time.Date(2026, time.November, 30, 18, 4, 0, 0, time.UTC)
	metric := k8sPodMetric{at: end, windowEnd: end, times: []time.Time{end}, values: []float64{1}, latest: 1}
	pod := newK8sPodModel(k8sPodRequest{Namespace: "shop", Pod: "payment-0", From: "10m"})
	pod.loading, pod.width, pod.height, pod.cpu, pod.updatedAt = false, 100, 50, metric, end
	if view := pod.View(); !strings.Contains(view, "Updated 06:04:00 PM UTC") || !strings.Contains(view, "05:54 PM  →  06:04 PM  (10m) UTC") {
		t.Fatal("pod header and chart should use 12-hour time with PM")
	}
	workload := newK8sDeploymentModel(k8sDeploymentRequest{Namespace: "shop", Deployment: "payment", From: "10m"})
	workload.loading, workload.width, workload.height = false, 100, 50
	workload.data = k8sDeploymentData{cpu: map[string]k8sPodMetric{"payment-0": metric}, updatedAt: end}
	if view := workload.View(); !strings.Contains(view, "Updated 06:04:00 PM UTC") || !strings.Contains(view, "05:54 PM  →  06:04 PM  (10m) UTC") {
		t.Fatal("workload header and chart should use 12-hour time with PM")
	}
}

func TestK8sMetricErrorTextRemovesTerminalSequences(t *testing.T) {
	got := cleanK8sText("\x1b[2mhello\x1b[0m\n\x1b]11;?\x07world")
	if got != "hello world" {
		t.Fatalf("unexpected cleaned error: %q", got)
	}
}

func TestK8sPodOptionalMetricsOnlyRenderWhenAvailable(t *testing.T) {
	now := time.Now().UTC().Truncate(30 * time.Second).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prometheus/api/v1/series":
			_, _ = w.Write([]byte(`{"status":"success","data":[{"__name__":"http.server.request.duration.count","k8s.pod.name":"pod","http.response.status_code":"200"},{"__name__":"http.server.request.duration.count","k8s.pod.name":"pod"},{"__name__":"http.server.request.duration.bucket","k8s.pod.name":"pod"},{"__name__":"k8s.container.cpu_limit","k8s.pod.name":"pod"}]}`))
		case "/prometheus/api/v1/query_range":
			expr := r.URL.Query().Get("query")
			if !strings.Contains(expr, `"k8s.pod.name"="pod"`) || r.URL.Query().Get("stream") != "metrics" {
				t.Errorf("unexpected optional query: %s", r.URL.String())
			}
			if strings.Contains(expr, `=~"5.."`) {
				_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
				return
			}
			value := "1.2"
			if strings.Contains(expr, "histogram_quantile") {
				value = "120"
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"%s"],[%d,"%s"]]}]}}`, now-60, value, now, value)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	request := k8sPodRequest{Profile: config.Profile{URL: server.URL, Username: "admin", Password: "admin"}, Mapping: config.K8sContext{MetricsDataset: "metrics"}, Pod: "pod", Namespace: "shop", From: "1h"}
	extra, err := fetchK8sPodExtras(request)
	if err != nil {
		t.Fatal(err)
	}
	if extra.requests.latest != 1.2 || !extra.errors.at.IsZero() || !strings.Contains(extra.errors.query, `=~"5.."`) || extra.latency.latest != 120 || extra.latencyTitle != "Latency p95" || extra.cpuLimit.at.IsZero() {
		t.Fatalf("unexpected optional metrics: %+v", extra)
	}
	model := newK8sPodModel(request)
	model.loading, model.extra, model.height = false, extra, 80
	view := model.View()
	for _, fragment := range []string{"Requests", "REQUESTS/S", "5XX ERRORS/S", "LATENCY P95"} {
		if !strings.Contains(view, fragment) {
			t.Errorf("dashboard missing %q", fragment)
		}
	}
}

func TestK8sPodRefreshKeepsPendingOptionalMetrics(t *testing.T) {
	m := newK8sPodModel(k8sPodRequest{Namespace: "shop", Pod: "payment-0", From: "10m"})
	initialExtraID := m.extraLoadID
	initialContext := m.request.ctx
	loaded, _ := m.Update(k8sPodLoadedMsg{loadID: m.loadID})
	m = loaded.(k8sPodModel)
	refreshed, _ := m.Update(k8sRefreshMsg{})
	m = refreshed.(k8sPodModel)
	if !m.extrasPending || m.extraLoadID != initialExtraID || initialContext.Err() != nil {
		t.Fatal("resource refresh canceled pending optional metrics")
	}
	metric := k8sPodMetric{latest: 2, at: time.Now()}
	updated, _ := m.Update(k8sPodExtrasMsg{loadID: initialExtraID, extra: k8sPodExtraMetrics{requests: metric}})
	m = updated.(k8sPodModel)
	if m.extrasPending || m.extra.requests.latest != 2 {
		t.Fatal("slow optional metrics were discarded after resource refresh")
	}
	m.loading = false
	m.extra.cpuLimit = k8sPodMetric{latest: 1, at: time.Now()}
	refreshed, _ = m.Update(k8sRefreshMsg{})
	m = refreshed.(k8sPodModel)
	if m.extra.cpuLimit.latest != 1 {
		t.Fatal("refresh hid configured resource limits while replacement was pending")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")})
	m = updated.(k8sPodModel)
	updated, _ = m.Update(k8sPodExtrasMsg{loadID: initialExtraID, extra: k8sPodExtraMetrics{requests: k8sPodMetric{latest: 99}}})
	m = updated.(k8sPodModel)
	if m.extra.requests.latest == 99 {
		t.Fatal("old range replaced newer optional metrics")
	}
}

func TestK8sPodDashboardFitsSmallTerminal(t *testing.T) {
	m := newK8sPodModel(k8sPodRequest{Namespace: "shop", Pod: "api-0", From: "10m"})
	m.loading = false
	m.cpu = k8sPodMetric{latest: 1, at: time.Now()}
	m.width, m.height = 20, 6
	if view := m.View(); lipgloss.Width(view) > 20 {
		t.Fatalf("dashboard uses %d columns in 20-column terminal", lipgloss.Width(view))
	}
	m.width, m.height = 50, 6
	if view := m.View(); !strings.Contains(view, "╭") {
		t.Fatal("short terminal has no scrollable dashboard body")
	}
}

func TestK8sPodAverageLatencyUsesMatchingDurationCount(t *testing.T) {
	now := time.Now().UTC().Truncate(30 * time.Second).Unix()
	var latencyQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prometheus/api/v1/series":
			_, _ = w.Write([]byte(`{"status":"success","data":[{"__name__":"http_requests_total"},{"__name__":"http.server.duration.sum"},{"__name__":"http.server.duration.count"}]}`))
		case "/prometheus/api/v1/query_range":
			expression := r.URL.Query().Get("query")
			if strings.Contains(expression, " / ") {
				latencyQuery = expression
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"0.5"]]}]}}`, now)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	request := k8sPodRequest{
		Profile: config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping: config.K8sContext{MetricsDataset: "metrics"},
		Pod:     "pod", Namespace: "shop", From: "1h",
	}
	extra, err := fetchK8sPodExtras(request)
	if err != nil {
		t.Fatal(err)
	}
	if extra.latencyTitle != "Latency avg" || !strings.Contains(latencyQuery, "http.server.duration.count") || strings.Contains(latencyQuery, "http_requests_total") {
		t.Fatalf("average latency must use the matching duration count, query=%q, title=%q", latencyQuery, extra.latencyTitle)
	}
}

func TestK8sPodFailedErrorQueryDoesNotShowZero(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prometheus/api/v1/series":
			_, _ = w.Write([]byte(`{"status":"success","data":[{"__name__":"http.server.request.duration.count","http.response.status_code":"200"}]}`))
		case "/prometheus/api/v1/query_range":
			if strings.Contains(r.URL.Query().Get("query"), `=~"5.."`) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1795080000,"2"]]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	request := k8sPodRequest{
		Profile: config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping: config.K8sContext{MetricsDataset: "metrics"}, Namespace: "shop", Pod: "pod", From: "1h",
	}
	extra, err := fetchK8sPodExtras(request)
	if err != nil {
		t.Fatal(err)
	}
	if extra.requests.latest != 2 || !extra.errors.at.IsZero() {
		t.Fatalf("failed 5xx query should be hidden, not shown as zero: %+v", extra)
	}
}

func TestK8sPodMissing5xxShowsNoData(t *testing.T) {
	end := time.Now().UTC().Truncate(time.Minute)
	model := newK8sPodModel(k8sPodRequest{Namespace: "shop", Pod: "api-0", From: "10m"})
	model.loading, model.showQueries = false, true
	model.width, model.height, model.updatedAt = 100, 50, end
	model.extra.requests = k8sPodMetric{times: []time.Time{end}, values: []float64{1}, latest: 1, at: end, windowEnd: end}
	model.extra.errors.query = `sum(rate({"http_requests_total",status=~"5.."}[5m]))`
	view := model.View()
	if !strings.Contains(view, "No data") || !strings.Contains(view, "PROMQL  /  5xx errors/s") || strings.Contains(view, "5XX ERRORS/S · 0.00") {
		t.Fatalf("missing 5xx samples should show an empty chart and simple query: %s", view)
	}
}

func TestK8sHTTPCardsFitTerminalWidth(t *testing.T) {
	for _, width := range []int{74, 80, 87, 88, 100} {
		cardWidth := width
		if width >= 88 {
			cardWidth = (width - 2) / 2
		}
		lines := appendK8sCards(nil, []string{strings.Repeat("a", cardWidth), strings.Repeat("b", cardWidth)}, width)
		wantLines := 2
		if width >= 88 {
			wantLines = 1
		}
		if len(lines) != wantLines {
			t.Errorf("width %d: got %d rows, want %d", width, len(lines), wantLines)
		}
		for _, line := range lines {
			if got := lipgloss.Width(line); got > width {
				t.Errorf("width %d: card row uses %d columns", width, got)
			}
		}
	}
}

func TestResolveK8sContext(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	t.Setenv("KUBECONFIG", kubeconfig)
	mappings := map[string]config.K8sContext{
		"kind-parseable-box3": {MetricsDataset: "metrics"},
	}
	if got, err := resolveK8sContext("explicit", mappings); err != nil || got != "explicit" {
		t.Fatalf("explicit context = %q, %v", got, err)
	}
	if got, err := resolveK8sContext("", mappings); err != nil || got != "kind-parseable-box3" {
		t.Fatalf("single configured context = %q, %v", got, err)
	}
	if err := clientcmd.WriteToFile(clientcmdapi.Config{CurrentContext: "kind-parseable-box3"}, kubeconfig); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveK8sContext("", map[string]config.K8sContext{}); err != nil || got != "kind-parseable-box3" {
		t.Fatalf("active kubeconfig context = %q, %v", got, err)
	}
	if got, err := resolveK8sContext("override", mappings); err != nil || got != "override" {
		t.Fatalf("override context = %q, %v", got, err)
	}
}

func TestK8sDeploymentDefaults(t *testing.T) {
	for _, command := range []*cobra.Command{k8sDeploymentCmd, k8sStatefulSetCmd} {
		from, err := command.Flags().GetString("from")
		if err != nil || from != "10m" {
			t.Fatalf("%s default range = %q, %v", command.Name(), from, err)
		}
	}
}
