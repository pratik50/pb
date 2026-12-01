package cmd

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/parseablehq/pb/pkg/config"
)

func TestK8sWorkloadPodPatternExcludesOtherWorkloads(t *testing.T) {
	for _, test := range []struct {
		kind, ownPod, otherPod string
	}{
		{"deployment", "api-7f8c9d6b5-abc12", "api-worker-7f8c9d6b5-abc12"},
		{"statefulset", "api-0", "api-worker-0"},
	} {
		request := k8sDeploymentRequest{Namespace: "shop", Deployment: "api", Kind: test.kind}
		pattern := k8sWorkloadPodPattern(request)
		matcher := regexp.MustCompile("^" + pattern + "$")
		if !matcher.MatchString(test.ownPod) || matcher.MatchString(test.otherPod) {
			t.Errorf("%s pattern %q matched wrong pods", test.kind, pattern)
		}
		selector := k8sDeploymentSelector(request, "k8s.pod.cpu.usage")
		if !strings.Contains(selector, `"k8s.pod.name"=~"`+pattern+`"`) {
			t.Errorf("selector does not use %s pattern: %q", test.kind, selector)
		}
	}
}

func TestPartialWorkloadLimitDoesNotShowMisleadingPercentage(t *testing.T) {
	usage := k8sPodMetric{latest: 2, at: time.Now()}
	limit := k8sPodMetric{latest: 3, at: time.Now(), coverage: 2, total: 3, coverageKnown: true}
	view := deploymentSummary("CPU", usage, k8sPodMetric{}, limit, true, 100)
	if !strings.Contains(view, "2/3 pods") || strings.Contains(view, "of limit used") {
		t.Fatalf("partial limit coverage was not identified: %s", view)
	}
}

func TestK8sResourceSummaryUsesOnlyPodsWithCurrentUsage(t *testing.T) {
	now := time.Unix(120, 0)
	old := time.Unix(60, 0)
	usage := map[string]k8sPodMetric{
		"active": {at: now},
		"old":    {at: old},
	}
	limits := map[string]k8sPodMetric{
		"active":    {at: now},
		"old":       {at: old},
		"unrelated": {at: now},
	}
	pods := k8sMatchingResourcePods(usage, limits, now)
	if len(pods) != 1 || pods[0] != "active" {
		t.Fatalf("current resource pods = %v", pods)
	}
	covered, total := k8sResourceCoverage(limits, usage, map[string]bool{"active": true})
	if covered != 1 || total != 1 {
		t.Fatalf("current resource coverage = %d/%d, want 1/1", covered, total)
	}
}

func TestK8sWorkloadSummaryShowsTotalsInMinMode(t *testing.T) {
	at := time.Now().Truncate(time.Minute)
	metric := func(value float64) k8sPodMetric {
		return k8sPodMetric{latest: value, at: at, times: []time.Time{at}, values: []float64{value}}
	}
	model := newK8sDeploymentModel(k8sDeploymentRequest{Namespace: "shop", Deployment: "api", From: "10m"})
	model.loading, model.width, model.height, model.aggregate, model.perPod = false, 180, 70, "min", false
	model.data.cpu = map[string]k8sPodMetric{"api-a": metric(1), "api-b": metric(2)}
	model.data.cpuRequest = map[string]k8sPodMetric{"api-a": metric(1), "api-b": metric(2)}
	model.data.cpuLimit = map[string]k8sPodMetric{"api-a": metric(2), "api-b": metric(4)}
	view := model.View()
	for _, want := range []string{"Request: 3 CPU", "Limit:   6 CPU", "50.0%", "of limit used"} {
		if !strings.Contains(view, want) {
			t.Fatalf("min mode did not show workload total %q: %s", want, view)
		}
	}
	if strings.Contains(view, "separate pod") || strings.Contains(view, "coverage unknown") {
		t.Fatalf("min mode showed an unnecessary caveat: %s", view)
	}
}

func TestK8sAggregateControlOnlyHighlightsWhenPerPodIsOff(t *testing.T) {
	model := newK8sDeploymentModel(k8sDeploymentRequest{From: "10m"})
	model.aggregate = "max"
	controls := deploymentControls(model, 120)
	if !strings.Contains(controls, "[per pod]") || strings.Contains(controls, "[max]") {
		t.Fatalf("per-pod controls highlight an unused aggregate: %s", controls)
	}
	model.perPod = false
	controls = deploymentControls(model, 120)
	if !strings.Contains(controls, "[max]") || strings.Contains(controls, "[per pod]") {
		t.Fatalf("aggregate selection was not restored: %s", controls)
	}
}

func TestPodLimitTimestampMismatchHasAccurateLabel(t *testing.T) {
	usage := k8sPodMetric{latest: 2, at: time.Unix(120, 0)}
	limit := k8sPodMetric{latest: 4, at: time.Unix(60, 0), suppressPercent: true, timestampMismatch: true}
	view := deploymentSummary("CPU", usage, k8sPodMetric{}, limit, true, 100)
	if !strings.Contains(view, "sample time differs") || strings.Contains(view, "separate pod") || strings.Contains(view, "of limit used") {
		t.Fatalf("incorrect timestamp mismatch label: %s", view)
	}
}

func TestK8sSummaryKeepsLimitNotesInsideCard(t *testing.T) {
	usage := k8sPodMetric{latest: 156 * (1 << 20), at: time.Unix(120, 0)}
	limit := k8sPodMetric{latest: 1024 * (1 << 20), at: usage.at, suppressPercent: true, timestampMismatch: true, coverageKnown: true, coverage: 2, total: 3}
	for _, width := range []int{40, 56, 70, 88, 100} {
		view := deploymentSummary("Memory", usage, k8sPodMetric{latest: 512 * (1 << 20)}, limit, false, width)
		if !strings.Contains(view, "(sample time differs)") || !strings.Contains(view, "(2/3 pods)") {
			t.Fatalf("missing limit context at width %d: %s", width, view)
		}
		for _, line := range strings.Split(view, "\n") {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("summary line exceeds card width %d (%d): %q", width, got, line)
			}
		}
	}
}

func TestK8sDeploymentDashboardIgnoresOlderLoad(t *testing.T) {
	model := newK8sDeploymentModel(k8sDeploymentRequest{From: "10m"})
	changed, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	model = changed.(k8sDeploymentModel)
	if model.loadID != 2 || model.request.From != "30m" {
		t.Fatalf("range change did not start a new load: %+v", model)
	}
	changed, _ = model.Update(k8sDeploymentLoadedMsg{loadID: 1, data: k8sDeploymentData{updatedAt: time.Unix(1, 0)}})
	model = changed.(k8sDeploymentModel)
	if !model.loading || !model.data.updatedAt.IsZero() {
		t.Fatal("older deployment result was accepted while newer load was pending")
	}
	changed, _ = model.Update(k8sDeploymentLoadedMsg{loadID: 2, data: k8sDeploymentData{updatedAt: time.Unix(2, 0)}})
	model = changed.(k8sDeploymentModel)
	if model.loading || model.data.updatedAt.Unix() != 2 {
		t.Fatal("current deployment result was not accepted")
	}
}

func TestK8sDeploymentPromQLTracksChartMode(t *testing.T) {
	usageQuery := `avg by ("k8s.pod.name") ({"k8s.pod.cpu.usage"})`
	limitQuery := `sum by ("k8s.pod.name") ({"k8s.container.cpu_limit"})`
	sample := func(query string) k8sPodMetric {
		return k8sPodMetric{at: time.Unix(1, 0), query: query}
	}
	model := newK8sDeploymentModel(k8sDeploymentRequest{})
	model.data.cpu = map[string]k8sPodMetric{"web-0": sample(usageQuery)}
	model.data.cpuLimit = map[string]k8sPodMetric{"web-0": sample(limitQuery)}
	queryFor := func(label string) string {
		for _, item := range k8sDeploymentQueries(model) {
			if item.label == label {
				return item.query
			}
		}
		return ""
	}
	for _, step := range []struct {
		key, usage string
	}{
		{"", usageQuery},
		{"a", usageQuery},
		{"p", "avg(" + usageQuery + ")"},
		{"x", "max(" + usageQuery + ")"},
		{"p", usageQuery},
	} {
		if step.key != "" {
			updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(step.key)})
			if cmd != nil {
				t.Fatal("chart mode change should use existing samples")
			}
			model = updated.(k8sDeploymentModel)
		}
		if got := queryFor("CPU usage"); got != step.usage {
			t.Fatalf("after %q, CPU chart query = %q, want %q", step.key, got, step.usage)
		}
		if got := queryFor("CPU limit"); got != "" {
			t.Fatalf("after %q, unexpected CPU limit query = %q", step.key, got)
		}
	}
}

func TestK8sWorkloadHTTPQueryCombinesSelectedPods(t *testing.T) {
	request := k8sDeploymentRequest{Namespace: "shop", Deployment: "web"}
	selector := k8sDeploymentSelector(request, "http_requests_total")
	query := `sum by ("k8s.pod.name") (rate(` + selector + `[5m]))`
	metrics := map[string]k8sPodMetric{
		"web-abc-abc10": {at: time.Unix(1, 0), query: query},
		"web-abc-abc11": {at: time.Unix(1, 0), query: query},
	}
	item := k8sWorkloadSelectedQuery(request, "Requests/s", metrics, "total")
	if !strings.HasPrefix(item.query, "sum(") || strings.Count(item.query, `"k8s.pod.name"=`) != 2 || strings.Contains(item.query, `"k8s.pod.name"=~`) || !strings.Contains(item.query, " or ") {
		t.Fatalf("query does not reproduce the selected workload total: %s", item.query)
	}
}

func TestMixedDurationBucketsUseCommonMilliseconds(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expression := r.URL.Query().Get("query")
		if !strings.Contains(expression, "duration.bucket") {
			t.Errorf("unexpected bucket query: %s", expression)
		}
		bounds := []string{"0.1", "0.2", "+Inf"}
		pod := "web-abc-abc10"
		if strings.Contains(expression, `"http.server.duration.bucket"`) {
			bounds = []string{"100", "200", "+Inf"}
			pod = "web-abc-abc11"
		}
		_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"%s","le":"%s"},"values":[[%d,"5"]]},{"metric":{"k8s.pod.name":"%s","le":"%s"},"values":[[%d,"10"]]},{"metric":{"k8s.pod.name":"%s","le":"%s"},"values":[[%d,"10"]]}]}}`, pod, bounds[0], now.Unix(), pod, bounds[1], now.Unix(), pod, bounds[2], now.Unix())))
	}))
	defer server.Close()
	request := k8sDeploymentRequest{Profile: config.Profile{URL: server.URL, Username: "admin", Password: "admin"}, Mapping: config.K8sContext{MetricsDataset: "metrics"}, Namespace: "shop", Deployment: "web", From: "10m", windowStart: now.Add(-10 * time.Minute), windowEnd: now}
	duration := fetchK8sMixedDuration(request, []string{"http.server.request.duration.bucket", "http.server.duration.bucket"}, map[string]k8sPodMetric{"web-abc-abc10": {}, "web-abc-abc11": {}})
	if got := duration["p95"].latest; got != 190 {
		t.Fatalf("mixed bucket p95 = %v ms, want 190 ms", got)
	}
	if len(duration["p95"].sourceQueries) != 2 {
		t.Fatalf("mixed duration source queries missing: %+v", duration["p95"].sourceQueries)
	}
}

func TestMixedDurationInterpolatesDifferentBucketBoundaries(t *testing.T) {
	modern := map[float64]float64{100: 5, 200: 10, math.Inf(1): 10}
	legacy := map[float64]float64{150: 5, 250: 10, math.Inf(1): 10}
	if got := k8sCumulativeAt(modern, 150); got != 7.5 {
		t.Fatalf("modern cumulative count at 150 ms = %v, want 7.5", got)
	}
	if got := k8sCumulativeAt(legacy, 200); got != 7.5 {
		t.Fatalf("legacy cumulative count at 200 ms = %v, want 7.5", got)
	}
}

func TestK8sDeploymentOpensSelectedPromQL(t *testing.T) {
	model := newK8sDeploymentModel(k8sDeploymentRequest{From: "10m", Mapping: config.K8sContext{Profile: "local", MetricsDataset: "metrics"}})
	model.data.cpu = map[string]k8sPodMetric{"web-0": {at: time.Now(), query: `avg({"k8s.pod.cpu.usage"})`}}
	model.showQueries = true
	if _, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'P'}}); cmd == nil {
		t.Fatal("Shift+P should open the selected workload query")
	}
	model.showQueries = false
	if _, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'P'}}); cmd != nil {
		t.Fatal("Shift+P should require the PromQL panel to be open")
	}
}

func TestK8sDeploymentDashboardUsesSeparatePodSeries(t *testing.T) {
	now := time.Now().Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prometheus/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("step"); got != "30" {
			t.Errorf("1h deployment metric step = %q, want 30s", got)
		}
		expression := r.URL.Query().Get("query")
		if !strings.Contains(expression, ` by ("k8s.pod.name")`) || !strings.Contains(expression, `"k8s.pod.name"=~"demo-[^-]+-[a-z0-9]{5}"`) || r.URL.Query().Get("stream") != "metrics" {
			t.Errorf("unexpected deployment query: %s", r.URL.String())
		}
		if (strings.Contains(expression, "k8s.pod.cpu.usage") || strings.Contains(expression, "k8s.pod.memory.usage")) && !strings.HasPrefix(expression, `avg by ("k8s.pod.name")`) {
			t.Errorf("duplicate pod usage series must be averaged: %s", expression)
		}
		if !strings.Contains(expression, "k8s.pod.cpu.usage") && !strings.Contains(expression, "k8s.pod.memory.usage") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
			return
		}
		multiplier := 1.0
		if strings.Contains(expression, "k8s.pod.memory.usage") {
			multiplier = 1e6
		}
		var series []string
		for i := 1; i <= 3; i++ {
			series = append(series, fmt.Sprintf(`{"metric":{"k8s.pod.name":"demo-7f8c9d6b5-abc1%d"},"values":[[%d,"%.0f"],[%d,"%.0f"]]}`, i, now-60, float64(i)*multiplier, now, float64(i)*multiplier))
		}
		series = append(series, fmt.Sprintf(`{"metric":{"k8s.pod.name":"demo-worker-7f8c9d6b5-abc10"},"values":[[%d,"100"],[%d,"100"]]}`, now-60, now))
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[` + strings.Join(series, ",") + `]}}`))
	}))
	defer server.Close()
	request := k8sDeploymentRequest{
		Profile: config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping: config.K8sContext{MetricsDataset: "metrics", Profile: "pb-k8s-test"},
		Context: "production", Namespace: "shop", Deployment: "demo", From: "1h",
	}
	data := loadK8sDeployment(request)
	if data.err != nil || len(k8sDeploymentPods(data)) != 3 {
		t.Fatalf("unexpected deployment data: %+v", data)
	}
	pods := k8sDeploymentPods(data)
	if total := aggregateK8sMetric(data.cpu, pods, "total").latest; total != 6 {
		t.Fatalf("total CPU = %v, want 6", total)
	}
	if avg := aggregateK8sMetric(data.cpu, pods, "avg").latest; avg != 2 {
		t.Fatalf("average CPU = %v, want 2", avg)
	}
	model := newK8sDeploymentModel(request)
	model.loading, model.data, model.width, model.height = false, data, 180, 70
	view := model.View()
	for _, fragment := range []string{"pods 3", "CPU USAGE  /  CPU  /  BY POD", "MEMORY  /  MiB  /  BY POD", "demo-7f8c9d6b5-abc11", "demo-7f8c9d6b5-abc12", "demo-7f8c9d6b5-abc13", "auto refresh 15s"} {
		if !strings.Contains(view, fragment) {
			t.Errorf("deployment view missing %q", fragment)
		}
	}
	if strings.Contains(view, "LOGS") || strings.Contains(view, "METRICS") || strings.Count(deploymentControls(model, model.width), "╭") < 2 {
		t.Fatal("workload controls should have bordered range and aggregate groups without corner labels")
	}
	metadata := deploymentMetadata(model, "deployment", len(pods), model.width)
	if len(metadata) != 3 || !strings.Contains(metadata[0], "namespace") || !strings.Contains(metadata[0], "profile") || !strings.Contains(metadata[1], "deployment") || !strings.Contains(metadata[1], "context") || !strings.Contains(metadata[2], "pods") {
		t.Fatalf("workload header should show namespace/deployment/pods on the left and profile/context on the right: %q", metadata)
	}
	viewLines := strings.Split(view, "\n")
	if len(viewLines) != model.height || !strings.Contains(viewLines[len(viewLines)-1], "q back") {
		t.Fatalf("dashboard footer should stay on the terminal's bottom row: height=%d, last=%q", len(viewLines), viewLines[len(viewLines)-1])
	}
	statusLine := ""
	for _, line := range viewLines {
		if strings.Contains(line, "auto refresh 15s") {
			statusLine = line
			break
		}
	}
	if !strings.Contains(statusLine, "UTC") || !strings.HasPrefix(statusLine, " ") || lipgloss.Width(statusLine) != model.width {
		t.Fatalf("updated time should be UTC and right aligned above controls: %q", statusLine)
	}
	cpuWidth := (model.width - 2) / 2
	memoryWidth := model.width - cpuWidth - 2
	cpuSummary := deploymentSummary("CPU", aggregateK8sMetric(data.cpu, pods, "total"), k8sPodMetric{}, k8sPodMetric{}, true, cpuWidth)
	memorySummary := deploymentSummary("Memory", aggregateK8sMetric(data.memory, pods, "total"), k8sPodMetric{}, k8sPodMetric{}, false, memoryWidth)
	if got := lipgloss.Width(lipgloss.JoinHorizontal(lipgloss.Top, cpuSummary, "  ", memorySummary)); got != model.width {
		t.Fatalf("summary panels use %d columns, want terminal width %d", got, model.width)
	}
	cpuPanel := deploymentChart("CPU", data.cpu, pods, model.aggregate, model.perPod, model.request.From, data.updatedAt, cpuWidth, true, time.UTC)
	memoryPanel := deploymentChart("Memory", data.memory, pods, model.aggregate, model.perPod, model.request.From, data.updatedAt, memoryWidth, false, time.UTC)
	if got := lipgloss.Width(lipgloss.JoinHorizontal(lipgloss.Top, cpuPanel, "  ", memoryPanel)); got != model.width {
		t.Fatalf("chart panels use %d columns, want terminal width %d", got, model.width)
	}
	chart := deploymentChart("CPU", data.cpu, pods, model.aggregate, model.perPod, model.request.From, data.updatedAt, 90, true, time.UTC)
	chartLines := strings.Split(chart, "\n")
	if len(chartLines) < 2 || !strings.Contains(chartLines[1], "CPU USAGE  /  CPU  /  BY POD") || !strings.Contains(chartLines[1], "(1h) UTC") {
		t.Fatalf("chart time range should appear beside the title in UTC: %q", chartLines)
	}
	balancedLegend := false
	for _, line := range strings.Split(chart, "\n") {
		if strings.Contains(line, "demo-7f8c9d6b5-abc11") && strings.Contains(line, "demo-7f8c9d6b5-abc12") {
			balancedLegend = true
		}
	}
	if !balancedLegend {
		t.Fatal("pod legend should place two pods on the same row")
	}
	model.request.Kind = "statefulset"
	if statefulSetView := model.View(); !strings.Contains(statefulSetView, "STATEFULSET") || !strings.Contains(statefulSetView, "statefulset") {
		t.Fatal("StatefulSet dashboard should identify its workload type")
	}
	if command, _, err := K8sCmd.Find([]string{"sts"}); err != nil || command != k8sStatefulSetCmd {
		t.Fatalf("sts alias did not resolve to statefulset command: %v", err)
	}
	if !regexp.MustCompile("[\u2801-\u28ff]").MatchString(view) {
		t.Fatal("resource charts did not render braille lines")
	}
	if !strings.Contains(view, "CPU USAGE") || !strings.Contains(view, "MEMORY USAGE") {
		t.Fatal("resource summaries did not render")
	}
	for _, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > model.width {
			t.Fatalf("dashboard line is %d columns wide, want at most %d: %q", got, model.width, line)
		}
	}
	for _, width := range []int{80, 181} {
		resized := model
		resized.width = width
		for _, line := range strings.Split(resized.View(), "\n") {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("dashboard at width %d has a %d-column line: %q", width, got, line)
			}
		}
	}
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if changed := updated.(k8sDeploymentModel); changed.aggregate != "avg" || !changed.perPod {
		t.Fatal("average control should preserve the per-pod chart")
	}
	updated, _ = updated.(k8sDeploymentModel).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}})
	updated, _ = updated.(k8sDeploymentModel).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if changed := updated.(k8sDeploymentModel); changed.aggregate != "min" || changed.perPod {
		t.Fatal("minimum control should preserve the aggregate chart after per-pod is toggled off")
	}
	updated, cmd := model.Update(k8sRefreshMsg(time.Now()))
	if !updated.(k8sDeploymentModel).loading || cmd == nil {
		t.Fatal("15-second tick did not schedule a refresh")
	}
	model.scroll = 10
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if got := updated.(k8sDeploymentModel).scroll; got != 9 {
		t.Fatalf("up key scrolled to %d, want 9", got)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if got := updated.(k8sDeploymentModel).scroll; got != 11 {
		t.Fatalf("down key scrolled to %d, want 11", got)
	}
	updated, _ = model.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown, Action: tea.MouseActionPress})
	if got := updated.(k8sDeploymentModel).scroll; got != 13 {
		t.Fatalf("mouse wheel scrolled to %d, want 13", got)
	}
}

func TestK8sDeploymentRequestsUseAvailableHTTPMetrics(t *testing.T) {
	now := time.Now().UTC().Truncate(30 * time.Second).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prometheus/api/v1/series":
			if selector := r.URL.Query().Get("match[]"); !strings.Contains(selector, `"k8s.pod.name"=~"web-[^-]+-[a-z0-9]{5}"`) {
				t.Errorf("HTTP metric discovery should cover the workload, got %q", selector)
			}
			_, _ = w.Write([]byte(`{"status":"success","data":[{"__name__":"http.server.request.duration.count","k8s.pod.name":"web-7f8c9d6b5-abc10","http.response.status_code":"200"},{"__name__":"http.server.request.duration.count","k8s.pod.name":"web-7f8c9d6b5-abc11","http.response.status_code":"200"},{"__name__":"http.server.request.duration.bucket","k8s.pod.name":"web-7f8c9d6b5-abc11"}]}`))
		case "/prometheus/api/v1/query_range":
			expression := r.URL.Query().Get("query")
			if !strings.Contains(expression, `"k8s.pod.name"=~"web-[^-]+-[a-z0-9]{5}"`) {
				t.Errorf("HTTP metric query missing workload selector: %q", expression)
			}
			if strings.Contains(expression, "http.server.request.duration.bucket") {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"web-7f8c9d6b5-abc11","le":"0.1"},"values":[[%d,"0"]]},{"metric":{"k8s.pod.name":"web-7f8c9d6b5-abc11","le":"0.2"},"values":[[%d,"20"]]},{"metric":{"k8s.pod.name":"web-7f8c9d6b5-abc11","le":"+Inf"},"values":[[%d,"20"]]}]}}`, now, now, now)
				return
			}
			if strings.Contains(expression, `=~"5.."`) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"web-7f8c9d6b5-abc10"},"values":[[%d,"1"]]}]}}`, now)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"web-7f8c9d6b5-abc10"},"values":[[%d,"10"]]},{"metric":{"k8s.pod.name":"web-7f8c9d6b5-abc11"},"values":[[%d,"12"]]}]}}`, now, now)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	request := k8sDeploymentRequest{
		Profile:   config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping:   config.K8sContext{MetricsDataset: "metrics"},
		Namespace: "shop", Deployment: "web", From: "1h",
	}
	requests, errors, duration := fetchK8sDeploymentHTTP(request)
	if len(requests) != 2 || len(errors) != 1 || errors["web-7f8c9d6b5-abc10"].latest != 1 || duration["p95"].latest != 195 {
		t.Fatalf("unexpected HTTP metrics: requests=%v errors=%v duration=%v", requests, errors, duration)
	}
	if !strings.Contains(errors["web-7f8c9d6b5-abc10"].query, `=~"5.."`) || !strings.Contains(requests["web-7f8c9d6b5-abc11"].query, "rate(") {
		t.Fatal("HTTP readings should retain their own executed PromQL")
	}
	model := newK8sDeploymentModel(request)
	model.data = k8sDeploymentData{
		cpu:       map[string]k8sPodMetric{"web-7f8c9d6b5-abc10": {values: []float64{1}, times: []time.Time{time.Unix(now, 0)}, latest: 1, at: time.Unix(now, 0), windowEnd: time.Unix(now, 0), query: "sum by (k8s.pod.name) (k8s.pod.cpu.usage)"}},
		requests:  requests,
		errors:    errors,
		duration:  duration,
		updatedAt: time.Unix(now, 0),
	}
	opened, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	model = opened.(k8sDeploymentModel)
	queries := k8sDeploymentQueries(model)
	inline := strings.Join(deploymentRequestSection(model, []string{"web-7f8c9d6b5-abc10", "web-7f8c9d6b5-abc11"}, 180), "\n")
	if len(queries) < 4 || !strings.Contains(inline, "PROMQL") {
		t.Fatalf("workload dashboard missing inline HTTP queries: %+v", queries)
	}
	for _, line := range strings.Split(inline, "\n") {
		if got := lipgloss.Width(line); got > 180 {
			t.Fatalf("inline PromQL chart exceeds 180 columns (%d): %q", got, line)
		}
	}
	closed, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	if cmd != nil || closed.(k8sDeploymentModel).showQueries {
		t.Fatal("v should hide the inline workload PromQL panels")
	}
	section := deploymentRequestSection(model, []string{"web-7f8c9d6b5-abc10", "web-7f8c9d6b5-abc11"}, 180)
	joined := strings.Join(section, "\n")
	for _, want := range []string{"REQUESTS", "Requests", "5xx errors", "Duration p95", "p99", "p50"} {
		if !strings.Contains(joined, want) {
			t.Errorf("request section missing %q", want)
		}
	}
	for _, line := range section {
		if got := lipgloss.Width(line); got > 180 {
			t.Fatalf("request section line is %d columns wide: %q", got, line)
		}
	}
}

func TestK8sContainerLimitCoverageRequiresEveryContainer(t *testing.T) {
	catalog := k8sMetricCatalog{
		"k8s.container.cpu.usage": {
			{"k8s.pod.name": "api-0", "k8s.container.name": "app"},
			{"k8s.pod.name": "api-0", "k8s.container.name": "sidecar"},
		},
		"k8s.container.cpu_limit": {
			{"k8s.pod.name": "api-0", "k8s.container.name": "app"},
		},
	}
	complete := k8sContainerLimitCoverage(catalog, "k8s.container.cpu.usage", "k8s.container.cpu_limit")
	if complete["api-0"] {
		t.Fatal("one limited container hid an unlimited sidecar")
	}
	catalog["k8s.container.cpu_limit"] = append(catalog["k8s.container.cpu_limit"], map[string]string{"k8s.pod.name": "api-0", "k8s.container.name": "sidecar"})
	complete = k8sContainerLimitCoverage(catalog, "k8s.container.cpu.usage", "k8s.container.cpu_limit")
	if !complete["api-0"] {
		t.Fatal("complete container limits were not recognized")
	}
}

func TestK8sResourceCoverageNeedsCurrentLimitSample(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	usage := map[string]k8sPodMetric{"api-0": {at: now}}
	limits := map[string]k8sPodMetric{"api-0": {at: now.Add(-time.Minute)}}
	if covered, total := k8sResourceCoverage(limits, usage, map[string]bool{"api-0": true}); covered != 0 || total != 1 {
		t.Fatalf("old limit counted as current: %d/%d", covered, total)
	}
	limits["api-0"] = k8sPodMetric{at: now}
	if covered, total := k8sResourceCoverage(limits, usage, map[string]bool{"api-0": true}); covered != 1 || total != 1 {
		t.Fatalf("current limit not counted: %d/%d", covered, total)
	}
}

func TestK8sAggregateMarksMissingPods(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	series := map[string]k8sPodMetric{
		"api-0": {times: []time.Time{now.Add(-time.Minute), now}, values: []float64{2, 3}},
		"api-1": {times: []time.Time{now.Add(-time.Minute)}, values: []float64{5}},
	}
	metric := aggregateK8sMetric(series, []string{"api-0", "api-1"}, "total")
	if metric.latest != 3 || metric.coverage != 1 || metric.total != 2 {
		t.Fatalf("partial aggregate appeared complete: %+v", metric)
	}
}

func TestK8sDeploymentPublishesResourcesWhileHTTPPending(t *testing.T) {
	m := newK8sDeploymentModel(k8sDeploymentRequest{Namespace: "shop", Deployment: "api", From: "10m"})
	httpID, firstContext := m.httpLoadID, m.request.ctx
	metric := k8sPodMetric{latest: 1, at: time.Now()}
	updated, _ := m.Update(k8sDeploymentLoadedMsg{loadID: m.loadID, data: k8sDeploymentData{cpu: map[string]k8sPodMetric{"api-abc-abc10": metric}}})
	m = updated.(k8sDeploymentModel)
	if m.loading || !m.httpPending || m.data.cpu["api-abc-abc10"].latest != 1 {
		t.Fatal("resource metrics were held behind optional HTTP queries")
	}
	updated, _ = m.Update(k8sRefreshMsg{})
	m = updated.(k8sDeploymentModel)
	if firstContext.Err() != nil {
		t.Fatal("resource refresh canceled pending HTTP queries")
	}
	updated, _ = m.Update(k8sDeploymentHTTPMsg{loadID: httpID, requests: map[string]k8sPodMetric{"api-abc-abc10": metric}})
	m = updated.(k8sDeploymentModel)
	if m.data.requests["api-abc-abc10"].latest != 1 {
		t.Fatal("slow HTTP result was discarded")
	}
}

func TestK8sDeploymentErrorsKeepFirstStatusLabelPerPod(t *testing.T) {
	now := time.Now().UTC().Truncate(30 * time.Second).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prometheus/api/v1/series":
			_, _ = w.Write([]byte(`{"status":"success","data":[{"__name__":"http_requests_total","k8s.pod.name":"web-abc-abc10","http.response.status_code":"500","status":"500"},{"__name__":"http_requests_total","k8s.pod.name":"web-abc-abc11","status":"500"}]}`))
		case "/prometheus/api/v1/query_range":
			expression := r.URL.Query().Get("query")
			result := fmt.Sprintf(`{"metric":{"k8s.pod.name":"web-abc-abc10"},"values":[[%d,"10"]]},{"metric":{"k8s.pod.name":"web-abc-abc11"},"values":[[%d,"10"]]}`, now, now)
			if strings.Contains(expression, `"http.response.status_code"=~"5.."`) && strings.Contains(expression, `"status"=~"5.."`) {
				result = fmt.Sprintf(`{"metric":{"k8s.pod.name":"web-abc-abc10"},"values":[[%d,"2"]]},{"metric":{"k8s.pod.name":"web-abc-abc11"},"values":[[%d,"3"]]}`, now, now)
			} else if strings.Contains(expression, `"http.response.status_code"=~"5.."`) {
				result = fmt.Sprintf(`{"metric":{"k8s.pod.name":"web-abc-abc10"},"values":[[%d,"2"]]}`, now)
			} else if strings.Contains(expression, `"status"=~"5.."`) {
				result = fmt.Sprintf(`{"metric":{"k8s.pod.name":"web-abc-abc11"},"values":[[%d,"3"]]}`, now)
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, result)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	request := k8sDeploymentRequest{
		Profile:   config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping:   config.K8sContext{MetricsDataset: "metrics"},
		Namespace: "shop", Deployment: "web", From: "1h",
	}
	_, errors, _ := fetchK8sDeploymentHTTP(request)
	if errors["web-abc-abc10"].latest != 2 || errors["web-abc-abc11"].latest != 3 {
		t.Fatalf("a later status label replaced a pod's 5xx rate: %v", errors)
	}
}

func TestK8sRequestCountPriorityPerPod(t *testing.T) {
	catalog := k8sMetricCatalog{
		"http.server.request.duration.count": {
			{"k8s.pod.name": "payment-1"},
		},
		"http_server_request_duration_seconds_count": {
			{"k8s.pod.name": "payment-2"},
		},
		"http_requests_total": {
			{"k8s.pod.name": "payment-1"},
			{"k8s.pod.name": "payment-3"},
		},
		"parseable_incoming_requests": {
			{"k8s.pod.name": "payment-4"},
		},
	}
	selected := catalog.requestCountByPod()
	for pod, want := range map[string]string{
		"payment-1": "http.server.request.duration.count",
		"payment-2": "http_server_request_duration_seconds_count",
		"payment-3": "http_requests_total",
	} {
		if got := selected[pod]; got != want {
			t.Errorf("%s chose %q, want %q", pod, got, want)
		}
	}
	if _, ok := selected["payment-4"]; ok {
		t.Fatal("Parseable-specific request metric should not be selected")
	}
}

func TestK8sDeploymentUsesDifferentRequestCountersPerPod(t *testing.T) {
	windowEnd := time.Date(2026, time.November, 30, 6, 0, 0, 0, time.UTC)
	windowStart := windowEnd.Add(-6 * time.Hour)
	now := windowEnd.Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prometheus/api/v1/series":
			_, _ = w.Write([]byte(`{"status":"success","data":[{"__name__":"http.server.request.duration.count","k8s.pod.name":"payment-0"},{"__name__":"http_requests_total","k8s.pod.name":"payment-0"},{"__name__":"http_requests_total","k8s.pod.name":"payment-1"}]}`))
		case "/prometheus/api/v1/query_range":
			if got := r.URL.Query(); got.Get("start") != windowStart.Format(time.RFC3339) || got.Get("end") != windowEnd.Format(time.RFC3339) || got.Get("step") != "60" {
				t.Errorf("request counter used a different time grid: %s", r.URL.String())
			}
			expression := r.URL.Query().Get("query")
			name := "http_requests_total"
			if strings.Contains(expression, "http.server.request.duration.count") {
				name = "http.server.request.duration.count"
			}
			if name == "http_requests_total" {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"payment-0"},"values":[[%d,"99"]]},{"metric":{"k8s.pod.name":"payment-1"},"values":[[%d,"7"]]}]}}`, now, now)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"k8s.pod.name":"payment-0"},"values":[[%d,"3"]]}]}}`, now)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	request := k8sDeploymentRequest{
		Profile:   config.Profile{URL: server.URL, Username: "admin", Password: "admin"},
		Mapping:   config.K8sContext{MetricsDataset: "metrics"},
		Namespace: "shop", Deployment: "payment", Kind: "statefulset", From: "6h",
		windowStart: windowStart, windowEnd: windowEnd,
	}
	requests, _, _ := fetchK8sDeploymentHTTP(request)
	if len(requests) != 2 || requests["payment-0"].latest != 3 || requests["payment-1"].latest != 7 {
		t.Fatalf("expected one request counter per pod, got %v", requests)
	}
	if total := aggregateK8sMetric(requests, []string{"payment-0", "payment-1"}, "total").latest; total != 10 {
		t.Fatalf("expected both pods in the workload total, got %v", total)
	}
}

func TestK8sChartUsesSampleTimesWithoutFillingOutages(t *testing.T) {
	start := time.Unix(0, 0)
	metric := k8sPodMetric{
		times:  []time.Time{start, start.Add(2 * time.Minute), start.Add(4 * time.Minute), start.Add(20 * time.Minute)},
		values: []float64{1, 3, 5, 9},
	}
	segments := k8sChartSegments(metric, start, start.Add(20*time.Minute), 1)
	if len(segments) != 2 || len(segments[0]) != 3 || len(segments[1]) != 1 {
		t.Fatalf("outage should split real sample points: %+v", segments)
	}
	if !segments[0][1].Time.Equal(start.Add(2*time.Minute)) || segments[0][1].Value != 3 || segments[1][0].Value != 9 {
		t.Fatalf("chart changed sample times or values: %+v", segments)
	}
}

func TestK8sChartKeepsFetchedWindowAcrossRedraws(t *testing.T) {
	end := time.Now().Truncate(15 * time.Second)
	metric := k8sPodMetric{
		times:     []time.Time{end.Add(-time.Minute), end},
		values:    []float64{0.002, 0.003},
		latest:    0.003,
		at:        end,
		windowEnd: end,
	}
	first := podChart("CPU", metric, "payment", "1h", end.Add(2*time.Second), 80, true, time.UTC)
	second := podChart("CPU", metric, "payment", "1h", end.Add(12*time.Second), 80, true, time.UTC)
	if first != second {
		t.Fatal("chart shifted while no new metric response arrived")
	}
}

func TestK8sResourceChartsRenderUsageOnly(t *testing.T) {
	at := time.Now().Truncate(15 * time.Second)
	times := []time.Time{at.Add(-45 * time.Minute), at.Add(-30 * time.Minute), at.Add(-15 * time.Minute), at}
	for _, test := range []struct {
		name   string
		values []float64
		cpu    bool
	}{{"CPU", []float64{0.002, 0.003, 0.0015, 0.0025}, true}, {"Memory", []float64{500 << 20, 600 << 20, 550 << 20, 700 << 20}, false}} {
		metric := k8sPodMetric{times: times, values: test.values, latest: test.values[3], at: at, windowEnd: at}
		view := podChart(test.name, metric, "payment", "1h", at, 80, test.cpu, time.UTC)
		if strings.Contains(view, "Request") || strings.Contains(view, "Limit") || strings.Contains(view, "No samples") {
			t.Fatalf("%s usage chart contains reference data or lacks samples: %q", test.name, view)
		}
		if got := len(regexp.MustCompile("[\u2801-\u28ff]").FindAllString(view, -1)); got < 10 {
			t.Fatalf("%s usage series barely rendered (%d cells): %q", test.name, got, view)
		}
	}
}

func TestK8sCPUSummaryShowsCPUUnits(t *testing.T) {
	at := time.Now()
	metric := k8sPodMetric{latest: 0.002462, at: at, values: []float64{0.001, 0.002462}, times: []time.Time{at.Add(-time.Minute), at}}
	request := k8sPodMetric{latest: 0.25, at: at}
	limit := k8sPodMetric{latest: 1, at: at}
	view := deploymentSummary("CPU", metric, request, limit, true, 80)
	for _, text := range []string{"CPU USAGE", "0.002462 CPU", "Request: 0.25 CPU", "Limit:   1 CPU", "0.25%", "of limit used", "▏"} {
		if !strings.Contains(view, text) {
			t.Fatalf("CPU summary missing %q: %q", text, view)
		}
	}
	if strings.Index(view, "Request:") > strings.Index(view, "0.25%") || strings.Index(view, "Limit:") > strings.Index(view, "0.25%") {
		t.Fatalf("request and limit should appear above usage percentage: %q", view)
	}
	if !strings.Contains(view, "▁") || !strings.Contains(view, "0.002462 CPU") {
		t.Fatalf("small CPU usage is unreadable: %q", view)
	}
	for _, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > 80 {
			t.Fatalf("CPU card line is %d columns wide: %q", got, line)
		}
		if strings.Contains(line, "▏") && lipgloss.Width(strings.SplitN(line, "▏", 2)[0]) < 25 {
			t.Fatalf("usage bar should stay in the right column: %q", line)
		}
	}
	narrow := deploymentSummary("CPU", metric, request, limit, true, 30)
	for _, line := range strings.Split(narrow, "\n") {
		if got := lipgloss.Width(line); got > 30 {
			t.Fatalf("narrow CPU card line is %d columns wide: %q", got, line)
		}
	}
	noLimit := deploymentSummary("CPU", metric, request, k8sPodMetric{}, true, 80)
	if strings.Contains(noLimit, "%") || strings.Contains(noLimit, "of limit used") {
		t.Fatalf("CPU summary cannot show a percentage without a limit: %q", noLimit)
	}
	if !strings.Contains(noLimit, "Limit:   not set") {
		t.Fatalf("CPU summary should identify an unset limit: %q", noLimit)
	}
}

func TestK8sMemorySummaryShowsLimitUsage(t *testing.T) {
	metric := k8sPodMetric{latest: 512 << 20}
	request := k8sPodMetric{latest: 256 << 20}
	limit := k8sPodMetric{latest: 1024 << 20}
	view := deploymentSummary("Memory", metric, request, limit, false, 80)
	for _, text := range []string{"Request: 256.0 MiB", "Limit:   1024.0 MiB", "50.0%", "of limit used"} {
		if !strings.Contains(view, text) {
			t.Fatalf("memory summary missing %q: %q", text, view)
		}
	}
}
