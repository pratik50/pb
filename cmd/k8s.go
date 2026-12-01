// Copyright (c) 2024 Parseable, Inc
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/parseablehq/pb/pkg/config"
	"github.com/parseablehq/pb/pkg/datasets"
	internalHTTP "github.com/parseablehq/pb/pkg/http"
	"github.com/parseablehq/pb/pkg/ui"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/client-go/tools/clientcmd"
)

// K8sCmd groups the Kubernetes telemetry commands.
var K8sCmd = &cobra.Command{
	Use:   "k8s",
	Short: "Inspect Kubernetes telemetry stored in Parseable",
}

var k8sSetupCmd = &cobra.Command{
	Use:     "setup",
	Short:   "Connect a Kubernetes context to Parseable telemetry datasets",
	Long:    "Save the metrics dataset for a Kubernetes context. Choose from the datasets in the selected pb profile.",
	Example: "  pb k8s setup --context production\n  pb k8s setup --context production --profile prod --metrics-dataset pai-cluster-metrics",
	Args:    cobra.NoArgs,
	RunE:    runK8sSetup,
}

var k8sPodCmd = &cobra.Command{
	Use:     "pod <name>",
	Short:   "Show a Kubernetes pod's metrics",
	Example: "  pb k8s pod payment-123 -n shop",
	Args:    cobra.ExactArgs(1),
	RunE:    runK8sPod,
}

var k8sDashboardRanges = []string{"10m", "30m", "1h", "5h", "24h"}

func init() {
	K8sCmd.AddCommand(k8sSetupCmd, k8sPodCmd)
	k8sSetupCmd.Flags().String("context", "", "Kubeconfig context to configure")
	k8sSetupCmd.Flags().String("profile", "", "Saved pb profile (defaults to the active profile)")
	k8sSetupCmd.Flags().String("metrics-dataset", "", "Parseable Kubernetes metrics dataset (prompt on a terminal if omitted)")
	k8sSetupCmd.Flags().String("cluster-name", "", "Value of k8s.cluster.name when multiple clusters share a dataset")
	k8sPodCmd.Flags().String("context", "", "Kubeconfig context configured with pb k8s setup")
	k8sPodCmd.Flags().StringP("namespace", "n", "", "Pod namespace")
	k8sPodCmd.Flags().String("from", "10m", "Look back this far (10m, 30m, 1h, 5h or 24h)")
	k8sPodCmd.Flags().BoolP("interactive", "i", false, "Open dashboard (automatic on a terminal; kept for compatibility)")
}

// runK8sSetup saves the Parseable datasets to use for one kubeconfig context.
func runK8sSetup(cmd *cobra.Command, _ []string) error {
	contextName, _ := cmd.Flags().GetString("context")
	profileName, _ := cmd.Flags().GetString("profile")
	metricsDataset, _ := cmd.Flags().GetString("metrics-dataset")
	clusterName, _ := cmd.Flags().GetString("cluster-name")
	contextName = strings.TrimSpace(contextName)
	if contextName == "" {
		return newCLIError(ErrorInvalidInput, "--context is required (use a kubeconfig context name)", nil)
	}
	conf, err := config.ReadConfigFromFile()
	if err != nil {
		return fmt.Errorf("read pb profiles: %w", err)
	}
	if profileName == "" {
		profileName = conf.DefaultProfile
	}
	profile, ok := conf.Profiles[profileName]
	if !ok || profileName == "" {
		return newCLIError(ErrorNotFound, "pb profile not found; run pb login or supply --profile", nil)
	}
	items, err := datasets.FetchHomeDatasets(profile)
	if err != nil {
		return fmt.Errorf("list Parseable datasets: %w", err)
	}
	metricsDataset, err = selectK8sDataset(cmd, items, profileName, datasets.TypeMetrics, metricsDataset)
	if err != nil {
		return err
	}
	// Dataset fetching may refresh Cloud tokens in the saved config.
	conf, err = config.ReadConfigFromFile()
	if err != nil {
		return fmt.Errorf("reload pb profiles: %w", err)
	}
	if conf.K8sContexts == nil {
		conf.K8sContexts = make(map[string]config.K8sContext)
	}
	conf.K8sContexts[contextName] = config.K8sContext{
		Profile: profileName, MetricsDataset: metricsDataset, ClusterName: clusterName,
	}
	if err := config.WriteConfigToFile(conf); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Saved %s → profile %s\n  Metrics: %s\n", contextName, profileName, metricsDataset)
	return nil
}

// selectK8sDataset uses an explicit name or prompts when running in a terminal.
func selectK8sDataset(cmd *cobra.Command, items []datasets.Dataset, profileName, datasetType, selected string) (string, error) {
	names := datasets.NamesByType(items, datasetType)
	flagName := "--" + datasetType + "-dataset"
	if selected != "" {
		if !slices.Contains(names, selected) {
			return "", newCLIError(ErrorNotFound, fmt.Sprintf("%q is not a %s dataset in profile %q", selected, datasetType, profileName), nil)
		}
		return selected, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", newCLIError(ErrorInvalidInput, flagName+" is required outside an interactive terminal", nil)
	}
	if len(names) == 0 {
		return "", newCLIError(ErrorNotFound, "no "+datasetType+" dataset found in this pb profile", nil)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Which %s dataset contains Kubernetes telemetry for this context?\n", datasetType)
	for i, name := range names {
		fmt.Fprintf(cmd.OutOrStdout(), "  %d. %s\n", i+1, name)
	}
	fmt.Fprint(cmd.OutOrStdout(), "Choose number: ")
	var choice string
	if _, err := fmt.Fscanln(cmd.InOrStdin(), &choice); err != nil {
		return "", fmt.Errorf("read %s dataset choice: %w", datasetType, err)
	}
	index, err := strconv.Atoi(choice)
	if err != nil || index < 1 || index > len(names) {
		return "", newCLIError(ErrorInvalidInput, "invalid "+datasetType+" dataset choice", nil)
	}
	return names[index-1], nil
}

// runK8sPod opens the metrics dashboard for one pod.
func runK8sPod(cmd *cobra.Command, args []string) error {
	contextName, _ := cmd.Flags().GetString("context")
	namespace, _ := cmd.Flags().GetString("namespace")
	from, _ := cmd.Flags().GetString("from")
	if strings.TrimSpace(namespace) == "" {
		return newCLIError(ErrorInvalidInput, "--namespace is required", nil)
	}
	if _, _, err := k8sMetricWindow(from); err != nil {
		return newCLIError(ErrorInvalidInput, "invalid --from value", err)
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return newCLIError(ErrorInvalidInput, "pod dashboard requires a terminal", nil)
	}
	conf, err := config.ReadConfigFromFile()
	if err != nil {
		return err
	}
	contextName, err = resolveK8sContext(contextName, conf.K8sContexts)
	if err != nil {
		return err
	}
	mapping, ok := conf.K8sContexts[contextName]
	if !ok {
		return newCLIError(ErrorNotFound, fmt.Sprintf("context %q is not configured; run pb k8s setup --context %s", contextName, contextName), nil)
	}
	profile, ok := conf.Profiles[mapping.Profile]
	if !ok {
		return newCLIError(ErrorNotFound, fmt.Sprintf("pb profile %q no longer exists", mapping.Profile), nil)
	}
	request := k8sPodRequest{Profile: profile, Mapping: mapping, Context: contextName, Namespace: namespace, Pod: args[0], From: from}
	_, err = tea.NewProgram(newK8sPodModel(request), tea.WithAltScreen()).Run()
	return err
}

// resolveK8sContext uses the active kubeconfig context when none was supplied.
// A single saved pb mapping also works when kubeconfig is unavailable.
func resolveK8sContext(explicit string, mappings map[string]config.K8sContext) (string, error) {
	if name := strings.TrimSpace(explicit); name != "" {
		return name, nil
	}
	if kubeConfig, err := clientcmd.NewDefaultClientConfigLoadingRules().Load(); err == nil && kubeConfig.CurrentContext != "" {
		return kubeConfig.CurrentContext, nil
	}
	if len(mappings) == 1 {
		for name := range mappings {
			return name, nil
		}
	}
	return "", newCLIError(ErrorInvalidInput, "no active Kubernetes context; pass --context", nil)
}

type k8sPodRequest struct {
	Profile                config.Profile
	client                 *internalHTTP.HTTPClient
	ctx                    context.Context
	Mapping                config.K8sContext
	Context                string
	Namespace              string
	Pod                    string
	From                   string
	windowStart, windowEnd time.Time
}

// k8sPodMetric keeps sample times alongside values so charts retain gaps.
type k8sPodMetric struct {
	values            []float64
	times             []time.Time
	latest            float64
	at                time.Time
	windowStart       time.Time
	windowEnd         time.Time
	query             string
	sourceQueries     []string
	err               error
	pending           bool
	coverage          int
	total             int
	coverageKnown     bool
	suppressPercent   bool
	timestampMismatch bool
}

func escapeK8sPromQLLabel(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), `"`, `\"`)
}

func fetchK8sPodMetric(request k8sPodRequest, name string) (k8sPodMetric, error) {
	return fetchK8sPodMetricExpression(request, "sum("+k8sPodSelector(request, name, "")+")")
}

func fetchK8sPodUsageMetric(request k8sPodRequest, name string) (k8sPodMetric, error) {
	return fetchK8sPodMetricExpression(request, "avg("+k8sPodSelector(request, name, "")+")")
}

func k8sPodSelector(request k8sPodRequest, name, extraMatcher string) string {
	selector := "{"
	if name != "" {
		selector += strconv.Quote(name) + ","
	}
	selector += `"k8s.pod.name"="` + escapeK8sPromQLLabel(request.Pod) + `","k8s.namespace.name"="` + escapeK8sPromQLLabel(request.Namespace) + `"`
	if request.Mapping.ClusterName != "" {
		selector += `,"k8s.cluster.name"="` + escapeK8sPromQLLabel(request.Mapping.ClusterName) + `"`
	}
	if extraMatcher != "" {
		selector += "," + extraMatcher
	}
	return selector + "}"
}

// fetchK8sPodMetricExpression reads one pod's PromQL series from Parseable.
func fetchK8sPodMetricExpression(request k8sPodRequest, expression string) (k8sPodMetric, error) {
	metric := k8sPodMetric{query: expression}
	start, end := request.windowStart, request.windowEnd
	if end.IsZero() {
		var err error
		start, end, err = k8sMetricWindow(request.From)
		if err != nil {
			return metric, err
		}
	}
	metric.windowStart, metric.windowEnd = start, end
	params := url.Values{}
	params.Set("query", expression)
	params.Set("stream", request.Mapping.MetricsDataset)
	params.Set("start", start.UTC().Format(time.RFC3339))
	params.Set("end", end.Format(time.RFC3339))
	params.Set("step", strconv.Itoa(k8sMetricStep(start, end)))
	endpoint, err := url.JoinPath(request.Profile.URL, "prometheus/api/v1/query_range")
	if err != nil {
		return metric, err
	}
	req, err := http.NewRequestWithContext(k8sRequestContext(request.ctx), http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return metric, err
	}
	resp, err := k8sMetricsClient(request.Profile, request.client).DoAuthenticated(req)
	if err != nil {
		return metric, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		preview, _ := readLimitedErrorPreview(resp.Body)
		return metric, fmt.Errorf("metrics query failed: %s: %s", resp.Status, preview)
	}
	var result promqlResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result); err != nil {
		return metric, fmt.Errorf("decode pod metrics: %w", err)
	}
	if result.Status == "error" {
		return metric, fmt.Errorf("metrics query failed: %s", result.Error)
	}
	for _, series := range result.Data.Result {
		candidate := k8sPodMetric{windowStart: start, windowEnd: end, query: expression}
		for _, point := range series.Values {
			if len(point) != 2 {
				continue
			}
			stamp, ok := point[0].(float64)
			if !ok {
				continue
			}
			value, err := strconv.ParseFloat(fmt.Sprint(point[1]), 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			candidate.values = append(candidate.values, value)
			at := time.Unix(int64(stamp), 0)
			candidate.times = append(candidate.times, at)
			if at.After(candidate.at) {
				candidate.at, candidate.latest = at, value
			}
		}
		if candidate.at.After(metric.at) {
			metric = candidate
		}
	}
	return metric, nil
}

func cleanK8sText(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); {
		if value[i] == 0x1b && i+1 < len(value) {
			switch value[i+1] {
			case '[': // ANSI control sequence, such as a color or cursor command.
				i += 2
				for i < len(value) && (value[i] < 0x40 || value[i] > 0x7e) {
					i++
				}
				if i < len(value) {
					i++
				}
				continue
			case ']': // OSC sequence, terminated by BEL or ESC backslash.
				i += 2
				for i < len(value) && value[i] != 0x07 {
					if value[i] == 0x1b && i+1 < len(value) && value[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
				if i < len(value) && value[i] == 0x07 {
					i++
				}
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(value[i:])
		if r < 32 || r == 127 {
			out.WriteByte(' ')
		} else {
			out.WriteRune(r)
		}
		i += size
	}
	return out.String()
}

type k8sPodLoadedMsg struct {
	loadID    uint64
	cpu       k8sPodMetric
	memory    k8sPodMetric
	extra     k8sPodExtraMetrics
	metricErr error
}

type k8sPodExtrasMsg struct {
	loadID uint64
	extra  k8sPodExtraMetrics
	err    error
}

type k8sRefreshMsg time.Time

func k8sRefreshTick() tea.Cmd {
	return tea.Tick(15*time.Second, func(at time.Time) tea.Msg { return k8sRefreshMsg(at) })
}

// k8sPodModel holds the current pod readings and terminal navigation state.
type k8sPodModel struct {
	request        k8sPodRequest
	cancelLoad     context.CancelFunc
	extraCancel    context.CancelFunc
	extraLoadID    uint64
	extrasPending  bool
	extrasReady    bool
	editorOpen     bool
	loadID         uint64
	loading        bool
	metricErr      error
	cpu            k8sPodMetric
	memory         k8sPodMetric
	extra          k8sPodExtraMetrics
	width          int
	height         int
	scroll         int
	showQueries    bool
	querySelection int
	copyNotice     string
	showIST        bool
	updatedAt      time.Time
}

var k8sIST = time.FixedZone("IST", 5*60*60+30*60)

func k8sDashboardLocation(showIST bool) *time.Location {
	if showIST {
		return k8sIST
	}
	return time.UTC
}

func newK8sPodModel(request k8sPodRequest) k8sPodModel {
	request.client = k8sMetricsClient(request.Profile, request.client)
	ctx, cancel := context.WithCancel(context.Background())
	request.ctx = ctx
	return k8sPodModel{request: request, cancelLoad: cancel, extraCancel: cancel, extraLoadID: 1, extrasPending: true, loadID: 1, loading: true, width: 100, height: 25}
}

func (m *k8sPodModel) resetLoadContext() {
	if m.cancelLoad != nil {
		m.cancelLoad()
	}
	m.request.ctx, m.cancelLoad = context.WithCancel(context.Background())
}

func (m *k8sPodModel) preparePodRefresh(includeExtras bool) {
	if includeExtras {
		m.resetLoadContext()
		m.extraCancel, m.extraLoadID, m.extrasPending = m.cancelLoad, m.loadID, true
		return
	}
	m.request.ctx, m.cancelLoad = context.WithCancel(context.Background())
}

func (m k8sPodModel) Init() tea.Cmd { return tea.Batch(m.load(true), k8sRefreshTick()) }

func (m k8sPodModel) load(includeExtras bool) tea.Cmd {
	request := m.request
	loadID := m.loadID
	start, end, err := k8sMetricWindow(request.From)
	if err != nil {
		return func() tea.Msg { return k8sPodLoadedMsg{loadID: loadID, metricErr: err} }
	}
	request.windowStart, request.windowEnd = start, end
	resources := func() tea.Msg {
		var cpu, memory k8sPodMetric
		var cpuErr, memoryErr error
		var group sync.WaitGroup
		group.Add(2)
		go func() {
			defer group.Done()
			cpu, cpuErr = fetchK8sPodUsageMetric(request, "k8s.pod.cpu.usage")
		}()
		go func() {
			defer group.Done()
			memory, memoryErr = fetchK8sPodUsageMetric(request, "k8s.pod.memory.usage")
		}()
		group.Wait()
		return k8sPodLoadedMsg{loadID: loadID, cpu: cpu, memory: memory, metricErr: errors.Join(cpuErr, memoryErr)}
	}
	if !includeExtras {
		return resources
	}
	extras := func() tea.Msg {
		extra, err := fetchK8sPodExtras(request)
		return k8sPodExtrasMsg{loadID: m.extraLoadID, extra: extra, err: err}
	}
	return tea.Batch(resources, extras)
}

func (m k8sPodModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(1, msg.Width), max(3, msg.Height)
	case k8sPodLoadedMsg:
		if msg.loadID != m.loadID {
			return m, nil
		}
		m.loading = false
		m.cpu, m.memory = msg.cpu, msg.memory
		m.metricErr = errors.Join(m.metricErr, msg.metricErr)
		m.updatedAt = time.Now()
	case k8sPodExtrasMsg:
		if msg.loadID != m.extraLoadID {
			return m, nil
		}
		m.extrasPending = false
		m.extrasReady = true
		m.extraCancel = nil
		m.extra = msg.extra
		m.metricErr = errors.Join(m.metricErr, msg.err)
	case k8sPromQLCopiedMsg:
		m.copyNotice = "Copied " + msg.label
		if msg.err != nil {
			m.copyNotice = "Copy failed: " + msg.err.Error()
		}
	case k8sPromQLEditorClosedMsg:
		m.editorOpen = false
		m.copyNotice = ""
		if msg.err != nil {
			m.copyNotice = "PromQL editor: " + msg.err.Error()
		}
		if profile, client, err := reloadK8sMetricsClient(m.request.Mapping.Profile); err == nil {
			m.request.Profile, m.request.client = profile, client
		} else {
			m.copyNotice = "Reload profile: " + err.Error()
			return m, nil
		}
		m.loadID++
		m.loading, m.metricErr = true, nil
		m.preparePodRefresh(true)
		return m, m.load(true)
	case k8sRefreshMsg:
		if m.editorOpen {
			return m, k8sRefreshTick()
		}
		if m.loading {
			return m, k8sRefreshTick()
		}
		includeExtras := !m.extrasPending
		m.loading, m.metricErr = true, nil
		m.loadID++
		m.preparePodRefresh(includeExtras)
		return m, tea.Batch(m.load(includeExtras), k8sRefreshTick())
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			if m.cancelLoad != nil {
				m.cancelLoad()
			}
			if m.extraCancel != nil {
				m.extraCancel()
			}
			return m, tea.Quit
		case "up", "k":
			m.scroll = max(0, m.scroll-1)
		case "down", "j":
			m.scroll++
		case "pgup", "ctrl+b":
			m.scroll = max(0, m.scroll-max(1, m.height-7))
		case "pgdown", "ctrl+f":
			m.scroll += max(1, m.height-7)
		case "r":
			if m.loading {
				return m, nil
			}
			includeExtras := !m.extrasPending
			m.loading, m.metricErr = true, nil
			m.loadID++
			m.preparePodRefresh(includeExtras)
			return m, m.load(includeExtras)
		case "v":
			m.showQueries = !m.showQueries
			m.copyNotice = ""
		case "T":
			m.showIST = !m.showIST
		case "tab":
			if m.showQueries {
				if count := len(k8sPodQueries(m)); count > 0 {
					m.querySelection = (m.querySelection + 1) % count
				}
				m.copyNotice = ""
			}
		case "y":
			if m.showQueries {
				if item := selectedK8sPromQL(k8sPodQueries(m), m.querySelection); item.query != "" {
					return m, copyK8sPromQL(item)
				}
			}
		case "P":
			if m.showQueries {
				if item := selectedK8sPromQL(k8sPodQueries(m), m.querySelection); item.query != "" {
					if m.cancelLoad != nil {
						m.cancelLoad()
					}
					if m.extraCancel != nil {
						m.extraCancel()
					}
					m.loadID++
					m.extraLoadID++
					m.loading, m.extrasPending, m.editorOpen = false, false, true
					return m, openK8sPromQLEditor(m.request.Mapping.Profile, m.request.Mapping.MetricsDataset, m.request.From, item)
				}
			}
		case "1", "2", "3", "4", "5":
			m.request.From = k8sDashboardRanges[msg.String()[0]-'1']
			m.cpu, m.memory, m.extra = k8sPodMetric{}, k8sPodMetric{}, k8sPodExtraMetrics{}
			m.updatedAt = time.Time{}
			m.loading, m.metricErr, m.scroll = true, nil, 0
			m.loadID++
			if m.extraCancel != nil {
				m.extraCancel()
			}
			m.extrasPending = false
			m.extrasReady = false
			m.resetLoadContext()
			m.extraCancel, m.extraLoadID, m.extrasPending = m.cancelLoad, m.loadID, true
			return m, m.load(true)
		}
	}
	return m, nil
}

func k8sSparkline(values []float64, width int) string {
	if len(values) == 0 {
		return ""
	}
	blocks := []rune("▁▂▃▄▅▆▇█")
	low, high := values[0], values[0]
	for _, value := range values {
		low = min(low, value)
		high = max(high, value)
	}
	count := min(len(values), width)
	var out strings.Builder
	for i := 0; i < count; i++ {
		index := len(values) - 1
		if count > 1 {
			index = i * (len(values) - 1) / (count - 1)
		}
		value := values[index]
		level := 3
		if high > low {
			level = int(math.Round((value - low) / (high - low) * 7))
		}
		out.WriteRune(blocks[level])
	}
	return out.String()
}

func truncateK8sLine(value string, width int) string {
	runes := []rune(value)
	if len(runes) <= width {
		return value
	}
	return string(runes[:width-1]) + "…"
}

var _ tea.Model = k8sPodModel{}

// View renders a scrollable pod dashboard. All values come from Parseable.
func (m k8sPodModel) View() string {
	p := ui.Active
	location := k8sDashboardLocation(m.showIST)
	width := max(1, m.width)
	if width < 30 {
		return truncateK8sLine("PB Kubernetes pod: widen terminal", width)
	}
	muted := lipgloss.NewStyle().Foreground(p.Mute)
	updated := "loading"
	if !m.updatedAt.IsZero() {
		updated = m.updatedAt.In(location).Format("03:04:05 PM MST")
	}
	header := []string{
		lipgloss.NewStyle().Foreground(p.Accent).Bold(true).Render("PB  /  KUBERNETES  /  POD"),
	}
	header = append(header, k8sPodMetadata(m.request, width)...)
	header = append(header, lipgloss.NewStyle().Width(width).Align(lipgloss.Right).Render(muted.Render("Updated "+updated+"   ·   auto refresh 15s")))
	header = append(header, strings.Split(podControls(m), "\n")...)
	var body []string
	if m.loading && m.updatedAt.IsZero() {
		body = append(body, muted.Render("Loading pod telemetry..."))
	} else {
		cardWidth := width
		if width >= 88 {
			cardWidth = (width - 2) / 2
		}
		var queries []k8sPromQLItem
		if m.showQueries {
			queries = k8sPodQueries(m)
		}
		selected := m.querySelection
		if len(queries) > 0 {
			selected %= len(queries)
		}
		var summaries, charts []string
		pod := m.request.Pod
		if !m.cpu.at.IsZero() {
			request, limit := m.extra.cpuRequest, m.extra.cpuLimit
			request.pending, limit.pending = !m.extrasReady, !m.extrasReady
			limit.suppressPercent = !limit.at.Equal(m.cpu.at)
			limit.timestampMismatch = limit.suppressPercent
			summary := deploymentSummary("CPU", m.cpu, request, limit, true, cardWidth)
			summaries = append(summaries, summary)
			chart := podChart("CPU", m.cpu, pod, m.request.From, m.updatedAt, cardWidth, true, location)
			if m.showQueries {
				chart = appendK8sPromQLPanels(chart, cardWidth, queries, selected, "CPU usage")
			}
			charts = append(charts, chart)
		}
		if !m.memory.at.IsZero() {
			request, limit := m.extra.memoryRequest, m.extra.memoryLimit
			request.pending, limit.pending = !m.extrasReady, !m.extrasReady
			limit.suppressPercent = !limit.at.Equal(m.memory.at)
			limit.timestampMismatch = limit.suppressPercent
			summary := deploymentSummary("Memory", m.memory, request, limit, false, cardWidth)
			summaries = append(summaries, summary)
			chart := podChart("Memory", m.memory, pod, m.request.From, m.updatedAt, cardWidth, false, location)
			if m.showQueries {
				chart = appendK8sPromQLPanels(chart, cardWidth, queries, selected, "Memory usage")
			}
			charts = append(charts, chart)
		}
		body = appendDeploymentPanels(body, summaries, width)
		body = append(body, "")
		body = appendDeploymentPanels(body, charts, width)
		if len(charts) == 0 {
			body = append(body, muted.Render("No pod metrics in this time range."))
		}
		if m.metricErr != nil {
			body = append(body, lipgloss.NewStyle().Foreground(p.Err).Render(truncateK8sLine("Metrics: "+cleanK8sText(m.metricErr.Error()), width)))
		}
		if !m.extra.requests.at.IsZero() || !m.extra.errors.at.IsZero() || !m.extra.latency.at.IsZero() {
			body = append(body, "", lipgloss.NewStyle().Foreground(p.Text).Bold(true).Render("Requests"), "")
			var requestCards []string
			if !m.extra.requests.at.IsZero() {
				card := k8sSignalCard("Requests/s", m.extra.requests, cardWidth, m.request.From, m.updatedAt, "req/s", location)
				if m.showQueries {
					card = appendK8sPromQLPanels(card, cardWidth, queries, selected, "Requests/s")
				}
				requestCards = append(requestCards, card)
			}
			if m.extra.errors.query != "" {
				card := k8sSignalCard("5xx errors/s", m.extra.errors, cardWidth, m.request.From, m.updatedAt, "err/s", location)
				if m.showQueries {
					card = appendK8sPromQLPanels(card, cardWidth, queries, selected, "5xx errors/s")
				}
				requestCards = append(requestCards, card)
			}
			if !m.extra.latency.at.IsZero() {
				card := k8sSignalCard(m.extra.latencyTitle, m.extra.latency, cardWidth, m.request.From, m.updatedAt, "ms", location)
				if m.showQueries {
					card = appendK8sPromQLPanels(card, cardWidth, queries, selected, m.extra.latencyTitle)
				}
				requestCards = append(requestCards, card)
			}
			body = appendK8sCards(body, requestCards, width)
		}
	}
	footerText := "1–5 range   Shift+T UTC/IST   v view PromQL   ↑↓ scroll   r refresh   q back"
	if m.showQueries {
		queries := k8sPodQueries(m)
		footerText = "No PromQL available   v hide   q back"
		if len(queries) > 0 {
			selected := k8sPromQLSelectedIndex(queries, m.querySelection)
			footerText = fmt.Sprintf("%d/%d %s   Tab select   y copy   Shift+P edit   Shift+T UTC/IST   ↑↓ scroll   v hide", selected+1, len(queries), queries[selected].label)
		}
	}
	if m.copyNotice != "" {
		footerText = m.copyNotice + "   ·   " + footerText
	}
	footer := muted.Render(truncateK8sLine(footerText, width))
	height := max(3, m.height)
	if len(header) > height-3 {
		header = header[:height-3]
	}
	visible := max(1, height-len(header)-2)
	maxScroll := max(0, len(body)-visible)
	scroll := min(m.scroll, maxScroll)
	end := min(len(body), scroll+visible)
	window := append(append([]string{}, header...), body[scroll:end]...)
	for len(window) < height-2 {
		window = append(window, "")
	}
	window = append(window, "", footer)
	return lipgloss.NewStyle().Width(width).Render(strings.Join(window, "\n"))
}

// k8sPodMetadata aligns pod details like the workload dashboard header.
func k8sPodMetadata(request k8sPodRequest, width int) []string {
	p := ui.Active
	label := lipgloss.NewStyle().Foreground(p.Accent).Bold(true)
	value := lipgloss.NewStyle().Foreground(p.Text)
	field := func(name, content string) string {
		return label.Render(name+" ") + value.Render(content)
	}
	left := []string{field("namespace", request.Namespace), field("pod", request.Pod)}
	right := []string{field("profile", request.Mapping.Profile), field("context", request.Context)}
	leftWidth := max(lipgloss.Width(left[0]), lipgloss.Width(left[1]))
	rightWidth := max(lipgloss.Width(right[0]), lipgloss.Width(right[1]))
	if leftWidth+rightWidth+3 <= width {
		return []string{
			left[0] + strings.Repeat(" ", width-lipgloss.Width(left[0])-lipgloss.Width(right[0])) + right[0],
			left[1] + strings.Repeat(" ", width-lipgloss.Width(left[1])-lipgloss.Width(right[1])) + right[1],
		}
	}
	stacked := append(left, right...)
	for i, line := range stacked {
		stacked[i] = lipgloss.NewStyle().MaxWidth(width).Render(line)
	}
	return stacked
}

func podControls(m k8sPodModel) string {
	var ranges []string
	for _, span := range k8sDashboardRanges {
		ranges = append(ranges, deploymentButton(span, m.request.From == span))
	}
	return strings.Join(ranges, " ")
}

func k8sSignalCard(name string, metric k8sPodMetric, width int, span string, end time.Time, unit string, location *time.Location) string {
	title := name
	if !metric.at.IsZero() {
		title = fmt.Sprintf("%s · %.2f %s", name, metric.latest, unit)
	}
	if k8sMetricStale(metric) {
		title += " (stale)"
	}
	return k8sResourceChart(title, map[string]k8sPodMetric{"signal": metric}, []string{"signal"}, "total", true, span, end, width, unit, 1, false, location)
}

func appendK8sCards(body, cards []string, width int) []string {
	for i := 0; i < len(cards); {
		if width >= 88 && i+1 < len(cards) {
			body = append(body, strings.Split(lipgloss.JoinHorizontal(lipgloss.Top, cards[i], "  ", cards[i+1]), "\n")...)
			i += 2
		} else {
			body = append(body, strings.Split(cards[i], "\n")...)
			i++
		}
	}
	return body
}
