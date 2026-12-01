package cmd

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NimbleMarkets/ntcharts/linechart/timeserieslinechart"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mbndr/figlet4go"
	"github.com/parseablehq/pb/pkg/config"
	internalHTTP "github.com/parseablehq/pb/pkg/http"
	"github.com/parseablehq/pb/pkg/ui"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var k8sDeploymentCmd = &cobra.Command{
	Use:     "deployment <name>",
	Short:   "Open a deployment metrics dashboard from Parseable telemetry",
	Example: "  pb k8s deployment payment -n shop",
	Args:    cobra.ExactArgs(1),
	RunE:    runK8sDeployment,
}

var k8sStatefulSetCmd = &cobra.Command{
	Use:     "statefulset <name>",
	Aliases: []string{"sts"},
	Short:   "Open a StatefulSet metrics dashboard from Parseable telemetry",
	Example: "  pb k8s statefulset database -n shop",
	Args:    cobra.ExactArgs(1),
	RunE:    runK8sDeployment,
}

func init() {
	K8sCmd.AddCommand(k8sDeploymentCmd)
	K8sCmd.AddCommand(k8sStatefulSetCmd)
	for _, command := range []*cobra.Command{k8sDeploymentCmd, k8sStatefulSetCmd} {
		command.Flags().String("context", "", "Kubeconfig context configured with pb k8s setup")
		command.Flags().StringP("namespace", "n", "", "Workload namespace")
		command.Flags().String("from", "10m", "Look back this far (10m, 30m, 1h, 5h or 24h)")
		command.Flags().BoolP("interactive", "i", false, "Open dashboard (automatic on a terminal; kept for compatibility)")
	}
}

type k8sDeploymentRequest struct {
	Profile                config.Profile
	client                 *internalHTTP.HTTPClient
	ctx                    context.Context
	Mapping                config.K8sContext
	Context                string
	Namespace              string
	Deployment             string
	Kind                   string
	From                   string
	PodNames               []string
	windowStart, windowEnd time.Time
}

// runK8sDeployment opens the same dashboard for a Deployment or StatefulSet.
func runK8sDeployment(cmd *cobra.Command, args []string) error {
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
		return newCLIError(ErrorInvalidInput, "workload dashboard requires a terminal", nil)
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
		return newCLIError(ErrorNotFound, fmt.Sprintf("context %q is not configured; run pb k8s setup", contextName), nil)
	}
	profile, ok := conf.Profiles[mapping.Profile]
	if !ok {
		return newCLIError(ErrorNotFound, fmt.Sprintf("pb profile %q no longer exists", mapping.Profile), nil)
	}
	request := k8sDeploymentRequest{Profile: profile, Mapping: mapping, Context: contextName, Namespace: namespace, Deployment: args[0], Kind: cmd.Name(), From: from}
	_, err = tea.NewProgram(newK8sDeploymentModel(request), tea.WithAltScreen(), tea.WithMouseCellMotion()).Run()
	return err
}

// k8sWorkloadPodPattern distinguishes Deployment pods from StatefulSet ordinals.
func k8sWorkloadPodPattern(request k8sDeploymentRequest) string {
	if request.PodNames != nil {
		if len(request.PodNames) == 0 {
			return "a^" // Successful lookup found no live pods.
		}
		quoted := make([]string, 0, len(request.PodNames))
		for _, name := range request.PodNames {
			quoted = append(quoted, regexp.QuoteMeta(name))
		}
		return "(" + strings.Join(quoted, "|") + ")"
	}
	if request.Kind == "statefulset" {
		return regexp.QuoteMeta(request.Deployment) + `-[0-9]+`
	}
	return regexp.QuoteMeta(request.Deployment) + `-[^-]+-[a-z0-9]{5}`
}

// k8sDeploymentSelector selects pods matching the requested workload kind and name.
func k8sDeploymentSelector(request k8sDeploymentRequest, name string) string {
	selector := "{"
	if name != "" {
		selector += strconv.Quote(name) + ","
	}
	selector += `"k8s.namespace.name"="` + escapeK8sPromQLLabel(request.Namespace) + `","k8s.pod.name"=~"` + escapeK8sPromQLLabel(k8sWorkloadPodPattern(request)) + `"`
	if request.Mapping.ClusterName != "" {
		selector += `,"k8s.cluster.name"="` + escapeK8sPromQLLabel(request.Mapping.ClusterName) + `"`
	}
	return selector + "}"
}

func fetchK8sDeploymentSignal(request k8sDeploymentRequest, name string) (map[string]k8sPodMetric, error) {
	aggregate := "sum"
	if name == "k8s.pod.cpu.usage" || name == "k8s.pod.memory.usage" {
		aggregate = "avg"
	}
	return fetchK8sDeploymentExpression(request, aggregate+" by (\"k8s.pod.name\") ("+k8sDeploymentSelector(request, name)+")")
}

// fetchK8sDeploymentExpression keeps a separate time series for each pod.
func fetchK8sDeploymentExpression(request k8sDeploymentRequest, expression string) (map[string]k8sPodMetric, error) {
	if request.PodNames != nil && len(request.PodNames) == 0 {
		return nil, nil
	}
	start, end := request.windowStart, request.windowEnd
	if end.IsZero() {
		var err error
		start, end, err = k8sMetricWindow(request.From)
		if err != nil {
			return nil, err
		}
	}
	params := url.Values{}
	params.Set("query", expression)
	params.Set("stream", request.Mapping.MetricsDataset)
	params.Set("start", start.UTC().Format(time.RFC3339))
	params.Set("end", end.Format(time.RFC3339))
	params.Set("step", strconv.Itoa(k8sMetricStep(start, end)))
	endpoint, err := url.JoinPath(request.Profile.URL, "prometheus/api/v1/query_range")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(k8sRequestContext(request.ctx), http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := k8sMetricsClient(request.Profile, request.client).DoAuthenticated(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		preview, _ := readLimitedErrorPreview(resp.Body)
		return nil, fmt.Errorf("workload metrics: %s: %s", resp.Status, preview)
	}
	var result promqlResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result); err != nil {
		return nil, err
	}
	if result.Status == "error" {
		return nil, fmt.Errorf("workload metrics: %s", result.Error)
	}
	podMatcher := regexp.MustCompile("^" + k8sWorkloadPodPattern(request) + "$")
	out := make(map[string]k8sPodMetric)
	for _, series := range result.Data.Result {
		pod := series.Metric["k8s.pod.name"]
		if !podMatcher.MatchString(pod) {
			continue
		}
		metric := k8sPodMetric{windowStart: start, windowEnd: end, query: expression}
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
			at := time.Unix(int64(stamp), 0)
			metric.values = append(metric.values, value)
			metric.times = append(metric.times, at)
			if at.After(metric.at) {
				metric.latest, metric.at = value, at
			}
		}
		if !metric.at.IsZero() {
			out[pod] = metric
		}
	}
	return out, nil
}

type k8sDeploymentData struct {
	cpu, memory                           map[string]k8sPodMetric
	cpuRequest, cpuLimit                  map[string]k8sPodMetric
	memoryRequest, memoryLimit            map[string]k8sPodMetric
	cpuLimitComplete, memoryLimitComplete map[string]bool
	requests, errors                      map[string]k8sPodMetric
	duration                              map[string]k8sPodMetric
	resourceErrors                        [4]error
	err                                   error
	updatedAt                             time.Time
}

// loadK8sDeployment fetches resource and HTTP metrics for the view.
func loadK8sDeployment(request k8sDeploymentRequest) k8sDeploymentData {
	data := loadK8sDeploymentResources(request)
	data.requests, data.errors, data.duration = fetchK8sDeploymentHTTP(request)
	data.cpuLimitComplete, data.memoryLimitComplete = fetchK8sDeploymentLimitCoverage(request)
	return data
}

func fetchK8sDeploymentLimitCoverage(request k8sDeploymentRequest) (map[string]bool, map[string]bool) {
	if request.PodNames != nil && len(request.PodNames) == 0 {
		return nil, nil
	}
	catalog, err := fetchK8sMetricCatalogNames(k8sPodRequest{
		Profile: request.Profile, client: request.client, ctx: request.ctx, Mapping: request.Mapping,
		Namespace: request.Namespace, From: request.From, windowStart: request.windowStart, windowEnd: request.windowEnd,
	}, k8sDeploymentSelector(request, ""), []string{
		"k8s.container.cpu.usage", "k8s.container.memory.usage", "k8s.container.cpu_limit", "k8s.container.memory_limit",
	})
	if err != nil {
		return nil, nil
	}
	return k8sContainerLimitCoverage(catalog, "k8s.container.cpu.usage", "k8s.container.cpu_limit"),
		k8sContainerLimitCoverage(catalog, "k8s.container.memory.usage", "k8s.container.memory_limit")
}

func loadK8sDeploymentResources(request k8sDeploymentRequest) k8sDeploymentData {
	request.client = k8sMetricsClient(request.Profile, request.client)
	var data k8sDeploymentData
	if request.windowEnd.IsZero() {
		request.windowStart, request.windowEnd, data.err = k8sMetricWindow(request.From)
		if data.err != nil {
			return data
		}
	}
	var errorsBySignal [6]error
	tasks := []struct {
		name string
		into *map[string]k8sPodMetric
	}{
		{"k8s.pod.cpu.usage", &data.cpu},
		{"k8s.pod.memory.usage", &data.memory},
		{"k8s.container.cpu_request", &data.cpuRequest},
		{"k8s.container.cpu_limit", &data.cpuLimit},
		{"k8s.container.memory_request", &data.memoryRequest},
		{"k8s.container.memory_limit", &data.memoryLimit},
	}
	var group sync.WaitGroup
	for i, task := range tasks {
		group.Add(1)
		go func() {
			defer group.Done()
			*task.into, errorsBySignal[i] = fetchK8sDeploymentSignal(request, task.name)
		}()
	}
	group.Wait()
	copy(data.resourceErrors[:], errorsBySignal[2:])
	for _, err := range errorsBySignal {
		if err != nil {
			data.err = err
			break
		}
	}
	data.updatedAt = time.Now()
	return data
}

func k8sDeploymentPods(data k8sDeploymentData) []string {
	set := make(map[string]bool)
	for pod := range data.cpu {
		set[pod] = true
	}
	for pod := range data.memory {
		set[pod] = true
	}
	for pod := range data.requests {
		set[pod] = true
	}
	pods := make([]string, 0, len(set))
	for pod := range set {
		pods = append(pods, pod)
	}
	sort.Strings(pods)
	return pods
}

func k8sMetricsForPods(metrics map[string]k8sPodMetric, names []string) map[string]k8sPodMetric {
	if names == nil || len(metrics) == 0 {
		return metrics
	}
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}
	filtered := make(map[string]k8sPodMetric)
	for name, metric := range metrics {
		if allowed[name] {
			filtered[name] = metric
		}
	}
	return filtered
}

func sameK8sPodNames(a, b []string) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

type k8sDeploymentLoadedMsg struct {
	loadID   uint64
	data     k8sDeploymentData
	podNames []string
}

type k8sDeploymentHTTPMsg struct {
	loadID                                uint64
	requests, errors                      map[string]k8sPodMetric
	duration                              map[string]k8sPodMetric
	cpuLimitComplete, memoryLimitComplete map[string]bool
	podNames                              []string
}

// k8sDeploymentModel holds dashboard data, controls, and scroll position.
type k8sDeploymentModel struct {
	request        k8sDeploymentRequest
	cancelLoad     context.CancelFunc
	httpCancel     context.CancelFunc
	httpLoadID     uint64
	httpPending    bool
	editorOpen     bool
	loadID         uint64
	data           k8sDeploymentData
	loading        bool
	width          int
	height         int
	scroll         int
	showQueries    bool
	querySelection int
	copyNotice     string
	showIST        bool
	aggregate      string
	perPod         bool
}

func newK8sDeploymentModel(request k8sDeploymentRequest) k8sDeploymentModel {
	request.client = k8sMetricsClient(request.Profile, request.client)
	ctx, cancel := context.WithCancel(context.Background())
	request.ctx = ctx
	return k8sDeploymentModel{request: request, cancelLoad: cancel, httpCancel: cancel, httpLoadID: 1, httpPending: true, loadID: 1, loading: true, width: 100, height: 25, aggregate: "total", perPod: true}
}

func (m *k8sDeploymentModel) resetLoadContext() {
	if m.cancelLoad != nil {
		m.cancelLoad()
	}
	m.request.ctx, m.cancelLoad = context.WithCancel(context.Background())
}

func (m k8sDeploymentModel) Init() tea.Cmd {
	return tea.Batch(m.load(true), k8sRefreshTick())
}

func (m *k8sDeploymentModel) prepareRefresh(includeHTTP bool) {
	if includeHTTP {
		m.resetLoadContext()
		m.httpCancel, m.httpLoadID, m.httpPending = m.cancelLoad, m.loadID, true
		return
	}
	m.request.ctx, m.cancelLoad = context.WithCancel(context.Background())
}

func (m k8sDeploymentModel) load(includeHTTP bool) tea.Cmd {
	request := m.request
	request.PodNames = nil
	loadID := m.loadID
	start, end, err := k8sMetricWindow(request.From)
	if err != nil {
		return func() tea.Msg { return k8sDeploymentLoadedMsg{loadID: loadID, data: k8sDeploymentData{err: err}} }
	}
	request.windowStart, request.windowEnd = start, end
	var once sync.Once
	resolved := func() k8sDeploymentRequest {
		once.Do(func() {
			if request.Context != "" {
				if names, err := resolveK8sWorkloadPods(request); err == nil {
					request.PodNames = names
				}
			}
		})
		return request
	}
	resources := func() tea.Msg {
		current := resolved()
		return k8sDeploymentLoadedMsg{loadID: loadID, data: loadK8sDeploymentResources(current), podNames: current.PodNames}
	}
	if !includeHTTP {
		return resources
	}
	httpMetrics := func() tea.Msg {
		current := resolved()
		var requests, failures, duration map[string]k8sPodMetric
		var cpuComplete, memoryComplete map[string]bool
		var group sync.WaitGroup
		group.Add(2)
		go func() {
			defer group.Done()
			requests, failures, duration = fetchK8sDeploymentHTTP(current)
		}()
		go func() {
			defer group.Done()
			cpuComplete, memoryComplete = fetchK8sDeploymentLimitCoverage(current)
		}()
		group.Wait()
		return k8sDeploymentHTTPMsg{
			loadID: m.httpLoadID, requests: requests, errors: failures, duration: duration,
			cpuLimitComplete: cpuComplete, memoryLimitComplete: memoryComplete, podNames: current.PodNames,
		}
	}
	return tea.Batch(resources, httpMetrics)
}

func (m k8sDeploymentModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(1, msg.Width), max(3, msg.Height)
	case k8sDeploymentLoadedMsg:
		if msg.loadID != m.loadID {
			return m, nil
		}
		podSetChanged := !sameK8sPodNames(m.request.PodNames, msg.podNames)
		m.request.PodNames = msg.podNames
		msg.data.requests = k8sMetricsForPods(m.data.requests, msg.podNames)
		msg.data.errors = k8sMetricsForPods(m.data.errors, msg.podNames)
		if !podSetChanged {
			msg.data.duration = m.data.duration
		}
		if !podSetChanged {
			msg.data.cpuLimitComplete, msg.data.memoryLimitComplete = m.data.cpuLimitComplete, m.data.memoryLimitComplete
		}
		m.data, m.loading = msg.data, false
	case k8sDeploymentHTTPMsg:
		if msg.loadID != m.httpLoadID {
			return m, nil
		}
		if msg.loadID == m.loadID {
			m.request.PodNames = msg.podNames
		}
		m.httpPending, m.httpCancel = false, nil
		m.data.requests = k8sMetricsForPods(msg.requests, m.request.PodNames)
		m.data.errors = k8sMetricsForPods(msg.errors, m.request.PodNames)
		if sameK8sPodNames(m.request.PodNames, msg.podNames) && len(m.data.requests) > 0 {
			m.data.duration = msg.duration
		}
		if sameK8sPodNames(m.request.PodNames, msg.podNames) {
			m.data.cpuLimitComplete, m.data.memoryLimitComplete = msg.cpuLimitComplete, msg.memoryLimitComplete
		}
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
		m.loading = true
		m.prepareRefresh(true)
		return m, m.load(true)
	case k8sRefreshMsg:
		if m.editorOpen {
			return m, k8sRefreshTick()
		}
		if m.loading {
			return m, k8sRefreshTick()
		}
		includeHTTP := !m.httpPending
		m.loading = true
		m.loadID++
		m.prepareRefresh(includeHTTP)
		return m, tea.Batch(m.load(includeHTTP), k8sRefreshTick())
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			if m.cancelLoad != nil {
				m.cancelLoad()
			}
			if m.httpCancel != nil {
				m.httpCancel()
			}
			return m, tea.Quit
		case "1", "2", "3", "4", "5":
			m.request.From = k8sDashboardRanges[msg.String()[0]-'1']
			m.data = k8sDeploymentData{}
			m.scroll, m.loading = 0, true
			m.loadID++
			if m.httpCancel != nil {
				m.httpCancel()
			}
			m.resetLoadContext()
			m.httpCancel, m.httpLoadID, m.httpPending = m.cancelLoad, m.loadID, true
			return m, m.load(true)
		case "t":
			m.aggregate = "total"
		case "a":
			m.aggregate = "avg"
		case "n":
			m.aggregate = "min"
		case "x":
			m.aggregate = "max"
		case "p":
			m.perPod = !m.perPod
		case "T":
			m.showIST = !m.showIST
		case "r":
			if m.loading {
				return m, nil
			}
			includeHTTP := !m.httpPending
			m.loading = true
			m.loadID++
			m.prepareRefresh(includeHTTP)
			return m, m.load(includeHTTP)
		case "v":
			m.showQueries = !m.showQueries
			m.copyNotice = ""
		case "tab":
			if m.showQueries {
				if count := len(k8sDeploymentQueries(m)); count > 0 {
					m.querySelection = (m.querySelection + 1) % count
				}
				m.copyNotice = ""
			}
		case "y":
			if m.showQueries {
				if item := selectedK8sPromQL(k8sDeploymentQueries(m), m.querySelection); item.query != "" {
					return m, copyK8sPromQL(item)
				}
			}
		case "P":
			if m.showQueries {
				if item := selectedK8sPromQL(k8sDeploymentQueries(m), m.querySelection); item.query != "" {
					if m.cancelLoad != nil {
						m.cancelLoad()
					}
					if m.httpCancel != nil {
						m.httpCancel()
					}
					m.loadID++
					m.httpLoadID++
					m.loading, m.httpPending, m.editorOpen = false, false, true
					return m, openK8sPromQLEditor(m.request.Mapping.Profile, m.request.Mapping.MetricsDataset, m.request.From, item)
				}
			}
		case "up", "k":
			m.scroll = max(0, m.scroll-1)
		case "down", "j":
			m.scroll++
		case "pgup":
			m.scroll = max(0, m.scroll-max(1, m.height-7))
		case "pgdown":
			m.scroll += max(1, m.height-7)
		}
	case tea.MouseMsg:
		if msg.Action == tea.MouseActionPress {
			switch msg.Button {
			case tea.MouseButtonWheelUp:
				m.scroll = max(0, m.scroll-3)
			case tea.MouseButtonWheelDown:
				m.scroll += 3
			}
		}
	}
	return m, nil
}

var _ tea.Model = k8sDeploymentModel{}

// View renders the workload dashboard with a fixed header and footer.
func (m k8sDeploymentModel) View() string {
	p := ui.Active
	location := k8sDashboardLocation(m.showIST)
	width := max(1, m.width)
	if width < 30 {
		return truncateK8sLine("PB Kubernetes workload: widen terminal", width)
	}
	muted := lipgloss.NewStyle().Foreground(p.Mute)
	pods := k8sDeploymentPods(m.data)
	kind := m.request.Kind
	if kind == "" {
		kind = "deployment"
	}
	updated := "loading"
	if !m.data.updatedAt.IsZero() {
		updated = m.data.updatedAt.In(location).Format("03:04:05 PM MST")
	}
	header := []string{
		lipgloss.NewStyle().Foreground(p.Accent).Bold(true).Render("PB  /  KUBERNETES  /  " + strings.ToUpper(kind)),
	}
	header = append(header, deploymentMetadata(m, kind, len(pods), width)...)
	header = append(header, lipgloss.NewStyle().Width(width).Align(lipgloss.Right).Render(muted.Render("Updated "+updated+"   ·   auto refresh 15s")))
	header = append(header, strings.Split(deploymentControls(m, width), "\n")...)
	var body []string
	if m.loading && m.data.updatedAt.IsZero() {
		body = append(body, muted.Render("Loading "+kind+" metrics..."))
	} else if m.data.err != nil && len(pods) == 0 {
		body = append(body, lipgloss.NewStyle().Foreground(p.Err).Render(truncateK8sLine(m.data.err.Error(), width)))
	} else if len(pods) == 0 {
		body = append(body, muted.Render("No pod metrics in this time range."))
	} else {
		// Summary cards show workload totals; the aggregate control changes only the charts.
		cpu := aggregateK8sMetric(m.data.cpu, pods, "total")
		memory := aggregateK8sMetric(m.data.memory, pods, "total")
		cpuWidth, memoryWidth := width, width
		if width >= 88 && !cpu.at.IsZero() && !memory.at.IsZero() {
			cpuWidth = (width - 2) / 2
			memoryWidth = width - cpuWidth - 2
		}
		var summaries []string
		var queries []k8sPromQLItem
		if m.showQueries {
			queries = k8sDeploymentQueries(m)
		}
		selected := m.querySelection
		if len(queries) > 0 {
			selected = k8sPromQLSelectedIndex(queries, selected)
		}
		if !cpu.at.IsZero() {
			cpuRequest := aggregateK8sMetric(m.data.cpuRequest, k8sMatchingResourcePods(m.data.cpu, m.data.cpuRequest, cpu.at), "total")
			cpuLimit := aggregateK8sMetric(m.data.cpuLimit, k8sMatchingResourcePods(m.data.cpu, m.data.cpuLimit, cpu.at), "total")
			cpuRequest.err, cpuLimit.err = m.data.resourceErrors[0], m.data.resourceErrors[1]
			cpuLimit.coverage, cpuLimit.total = k8sResourceCoverage(m.data.cpuLimit, m.data.cpu, m.data.cpuLimitComplete)
			cpuLimit.coverageKnown = true
			summary := deploymentSummary("CPU", cpu, cpuRequest, cpuLimit, true, cpuWidth)
			summaries = append(summaries, summary)
		}
		if !memory.at.IsZero() {
			memoryRequest := aggregateK8sMetric(m.data.memoryRequest, k8sMatchingResourcePods(m.data.memory, m.data.memoryRequest, memory.at), "total")
			memoryLimit := aggregateK8sMetric(m.data.memoryLimit, k8sMatchingResourcePods(m.data.memory, m.data.memoryLimit, memory.at), "total")
			memoryRequest.err, memoryLimit.err = m.data.resourceErrors[2], m.data.resourceErrors[3]
			memoryLimit.coverage, memoryLimit.total = k8sResourceCoverage(m.data.memoryLimit, m.data.memory, m.data.memoryLimitComplete)
			memoryLimit.coverageKnown = true
			summary := deploymentSummary("Memory", memory, memoryRequest, memoryLimit, false, memoryWidth)
			summaries = append(summaries, summary)
		}
		body = appendDeploymentPanels(body, summaries, width)
		var charts []string
		if !cpu.at.IsZero() {
			chart := deploymentChart("CPU", m.data.cpu, pods, m.aggregate, m.perPod, m.request.From, m.data.updatedAt, cpuWidth, true, location)
			if m.showQueries {
				chart = appendK8sPromQLPanels(chart, cpuWidth, queries, selected, "CPU usage")
			}
			charts = append(charts, chart)
		}
		if !memory.at.IsZero() {
			chart := deploymentChart("Memory", m.data.memory, pods, m.aggregate, m.perPod, m.request.From, m.data.updatedAt, memoryWidth, false, location)
			if m.showQueries {
				chart = appendK8sPromQLPanels(chart, memoryWidth, queries, selected, "Memory usage")
			}
			charts = append(charts, chart)
		}
		body = appendDeploymentPanels(body, charts, width)
		body = append(body, deploymentRequestSection(m, pods, width)...)
		if m.data.err != nil {
			body = append(body, lipgloss.NewStyle().Foreground(p.Err).Render(truncateK8sLine(m.data.err.Error(), width)))
		}
	}
	footerText := "1–5 range   t/a/n/x aggregate   p per-pod   Shift+T UTC/IST   v view PromQL   ↑↓ scroll   r refresh   q back"
	if m.showQueries {
		queries := k8sDeploymentQueries(m)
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
	scroll := min(m.scroll, max(0, len(body)-visible))
	end := min(len(body), scroll+visible)
	lines := append(append([]string{}, header...), body[scroll:end]...)
	for len(lines) < height-2 {
		lines = append(lines, "")
	}
	return lipgloss.NewStyle().Width(width).Render(strings.Join(append(lines, "", footer), "\n"))
}

func deploymentMetadata(m k8sDeploymentModel, kind string, podCount, width int) []string {
	p := ui.Active
	label := lipgloss.NewStyle().Foreground(p.Accent).Bold(true)
	value := lipgloss.NewStyle().Foreground(p.Text)
	field := func(name, content string) string {
		return label.Render(name+" ") + value.Render(content)
	}
	left := []string{field("namespace", m.request.Namespace), field(kind, m.request.Deployment), field("pods", fmt.Sprint(podCount))}
	right := []string{field("profile", m.request.Mapping.Profile), field("context", m.request.Context)}
	leftWidth := max(lipgloss.Width(left[0]), lipgloss.Width(left[1]), lipgloss.Width(left[2]))
	rightWidth := max(lipgloss.Width(right[0]), lipgloss.Width(right[1]))
	if leftWidth+rightWidth+3 <= width {
		return []string{
			left[0] + strings.Repeat(" ", width-lipgloss.Width(left[0])-lipgloss.Width(right[0])) + right[0],
			left[1] + strings.Repeat(" ", width-lipgloss.Width(left[1])-lipgloss.Width(right[1])) + right[1],
			left[2],
		}
	}
	stacked := append(left, right...)
	for i, line := range stacked {
		stacked[i] = lipgloss.NewStyle().MaxWidth(width).Render(line)
	}
	return stacked
}

func deploymentControls(m k8sDeploymentModel, width int) string {
	p := ui.Active
	border := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(p.Border).Padding(0, 1)
	var rangeParts []string
	for _, span := range k8sDashboardRanges {
		rangeParts = append(rangeParts, deploymentButton(span, m.request.From == span))
	}
	left := border.Render(strings.Join(rangeParts, "  "))
	var aggregateParts []string
	for _, item := range []struct{ label, key string }{{"total", "t"}, {"avg", "a"}, {"min", "n"}, {"max", "x"}} {
		aggregateParts = append(aggregateParts, deploymentButton(item.label, !m.perPod && m.aggregate == item.label))
	}
	aggregateParts = append(aggregateParts, deploymentButton("per pod", m.perPod))
	aggregate := border.Render(strings.Join(aggregateParts, "  "))
	right := aggregate
	if width >= lipgloss.Width(left)+lipgloss.Width(right)+4 {
		return lipgloss.JoinHorizontal(lipgloss.Top, left, strings.Repeat(" ", width-lipgloss.Width(left)-lipgloss.Width(right)), right)
	}
	if width < lipgloss.Width(right) {
		return lipgloss.NewStyle().Foreground(p.Mute).Render("1–5 range   t/a/n/x aggregate   p per pod")
	}
	return left + "\n" + lipgloss.NewStyle().Width(width).Align(lipgloss.Right).Render(right)
}

func deploymentButton(label string, selected bool) string {
	p := ui.Active
	if selected {
		return lipgloss.NewStyle().Foreground(p.Accent).Bold(true).Render("[" + label + "]")
	}
	return lipgloss.NewStyle().Foreground(p.Mute).Render(" " + label + " ")
}

func appendDeploymentPanels(body, panels []string, width int) []string {
	if width >= 88 && len(panels) >= 2 {
		return append(body, strings.Split(lipgloss.JoinHorizontal(lipgloss.Top, panels[0], "  ", panels[1]), "\n")...)
	}
	for _, panel := range panels {
		body = append(body, strings.Split(panel, "\n")...)
	}
	return body
}

// aggregateK8sMetric combines pod samples at each timestamp for the selected mode.
func aggregateK8sMetric(signals map[string]k8sPodMetric, pods []string, mode string) k8sPodMetric {
	byTime := make(map[int64][]float64)
	var result k8sPodMetric
	for _, pod := range pods {
		metric := signals[pod]
		if metric.windowEnd.After(result.windowEnd) {
			result.windowEnd = metric.windowEnd
		}
		if result.windowStart.IsZero() || !metric.windowStart.IsZero() && metric.windowStart.Before(result.windowStart) {
			result.windowStart = metric.windowStart
		}
		for i, at := range metric.times {
			if i < len(metric.values) {
				byTime[at.Unix()] = append(byTime[at.Unix()], metric.values[i])
			}
		}
	}
	stamps := make([]int64, 0, len(byTime))
	for stamp := range byTime {
		stamps = append(stamps, stamp)
	}
	sort.Slice(stamps, func(i, j int) bool { return stamps[i] < stamps[j] })
	for _, stamp := range stamps {
		values := byTime[stamp]
		value := values[0]
		switch mode {
		case "min":
			for _, next := range values[1:] {
				value = min(value, next)
			}
		case "max":
			for _, next := range values[1:] {
				value = max(value, next)
			}
		default:
			for _, next := range values[1:] {
				value += next
			}
			if mode == "avg" {
				value /= float64(len(values))
			}
		}
		result.values = append(result.values, value)
		result.times = append(result.times, time.Unix(stamp, 0))
		result.latest, result.at = value, time.Unix(stamp, 0)
		result.coverage, result.total = len(values), len(pods)
	}
	return result
}

func k8sMatchingResourcePods(usage, resources map[string]k8sPodMetric, at time.Time) []string {
	var pods []string
	for pod, metric := range usage {
		if metric.at.Equal(at) && !at.IsZero() && resources[pod].at.Equal(at) {
			pods = append(pods, pod)
		}
	}
	sort.Strings(pods)
	return pods
}

func k8sResourceCoverage(resources, usage map[string]k8sPodMetric, complete map[string]bool) (int, int) {
	coverage, total := 0, 0
	latest := time.Time{}
	for _, reading := range usage {
		if reading.at.After(latest) {
			latest = reading.at
		}
	}
	for pod, reading := range usage {
		if !reading.at.Equal(latest) || latest.IsZero() {
			continue
		}
		total++
		if resource, ok := resources[pod]; ok && (complete == nil || complete[pod]) && reading.at.Equal(latest) && resource.at.Equal(latest) && !latest.IsZero() {
			coverage++
		}
	}
	return coverage, total
}

func k8sContainerLimitCoverage(catalog k8sMetricCatalog, usageName, limitName string) map[string]bool {
	if len(catalog[usageName]) == 0 {
		return nil
	}
	usage := make(map[string]map[string]bool)
	limits := make(map[string]map[string]bool)
	unknown := make(map[string]bool)
	for _, item := range catalog[usageName] {
		pod, container := item["k8s.pod.name"], item["k8s.container.name"]
		if pod == "" {
			continue
		}
		if container == "" {
			unknown[pod] = true
			continue
		}
		if usage[pod] == nil {
			usage[pod] = make(map[string]bool)
		}
		usage[pod][container] = true
	}
	for _, item := range catalog[limitName] {
		pod, container := item["k8s.pod.name"], item["k8s.container.name"]
		if pod == "" || container == "" {
			continue
		}
		if limits[pod] == nil {
			limits[pod] = make(map[string]bool)
		}
		limits[pod][container] = true
	}
	complete := make(map[string]bool)
	for pod, containers := range usage {
		complete[pod] = len(containers) > 0 && !unknown[pod]
		for container := range containers {
			if !limits[pod][container] {
				complete[pod] = false
			}
		}
	}
	return complete
}

//go:embed fonts/thin_digits.flf
var k8sNumberFontData []byte

var k8sNumberFont = func() *figlet4go.AsciiRender {
	font := figlet4go.NewAsciiRender()
	if err := font.LoadBindataFont(k8sNumberFontData, "thin_digits"); err != nil {
		return nil
	}
	return font
}()

func deploymentSummary(name string, metric, request, limit k8sPodMetric, cpu bool, width int) string {
	p := ui.Active
	accent := p.Accent
	number := fmt.Sprintf("%.1f", metric.latest/(1<<20))
	readingUnit := "MiB"
	detail := "memory working set"
	if cpu {
		accent = p.Active
		number = fmt.Sprintf("%.2f", metric.latest)
		readingUnit = "CPU"
		detail = strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", metric.latest), "0"), ".") + " CPU"
	}
	labelText := strings.ToUpper(name) + " USAGE"
	if metric.total > 0 && metric.coverage < metric.total {
		labelText += fmt.Sprintf(" (%d/%d pods)", metric.coverage, metric.total)
	}
	if k8sMetricStale(metric) {
		labelText += " (stale)"
	}
	label := lipgloss.NewStyle().Foreground(accent).Bold(true).Render(labelText)
	muted := lipgloss.NewStyle().Foreground(p.Mute)
	innerWidth := max(1, width-4)
	leftWidth := max(16, innerWidth/2)
	readingStyle := lipgloss.NewStyle().Foreground(p.Text).Bold(true)
	reading := lipgloss.JoinHorizontal(lipgloss.Bottom, readingStyle.Render(k8sLargeNumber(number)), " "+readingStyle.Render(readingUnit))
	readingWidth := innerWidth
	if innerWidth >= 56 {
		readingWidth = leftWidth
	}
	if lipgloss.Width(reading) > readingWidth {
		reading = readingStyle.Render(number + " " + readingUnit)
	}
	left := []string{reading, muted.Render(detail)}
	if len(metric.values) > 1 {
		left = append(left, "", lipgloss.NewStyle().Foreground(accent).Render(k8sSparkline(metric.values, min(40, max(1, readingWidth-2)))))
	}
	content := strings.Join(left, "\n")
	amount := func(value float64) string {
		if cpu {
			return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", value), "0"), ".") + " CPU"
		}
		return fmt.Sprintf("%.1f MiB", value/(1<<20))
	}
	requestValue, limitValue := "not set", "not set"
	var limitNotes []string
	if request.pending {
		requestValue = "loading..."
	}
	if limit.pending {
		limitValue = "loading..."
	}
	if request.err != nil {
		requestValue = "unavailable"
	}
	if limit.err != nil {
		limitValue = "unavailable"
	}
	if request.latest > 0 {
		requestValue = amount(request.latest)
	}
	if limit.latest > 0 {
		limitValue = amount(limit.latest)
		if !limit.timestampMismatch && !limit.at.IsZero() && limit.at.Before(metric.at) {
			limitNotes = append(limitNotes, "stale")
		}
		if limit.suppressPercent {
			if limit.timestampMismatch {
				limitNotes = append(limitNotes, "sample time differs")
			}
		}
		if limit.total > 0 && limit.coverageKnown && limit.coverage < limit.total {
			limitNotes = append(limitNotes, fmt.Sprintf("%d/%d pods", limit.coverage, limit.total))
		}
	}
	right := []string{
		readingStyle.Render("Request: " + requestValue),
		readingStyle.Render("Limit:   " + limitValue),
	}
	for _, note := range limitNotes {
		right = append(right, muted.Render("("+note+")"))
	}
	if limit.latest > 0 && !limit.suppressPercent && (limit.total == 0 || limit.coverageKnown && limit.coverage == limit.total) {
		percent := metric.latest / limit.latest * 100
		percentText := fmt.Sprintf("%.1f%%", percent)
		if percent > 0 && percent < 1 {
			percentText = fmt.Sprintf("%.2f%%", percent)
		}
		right = append(right, "", lipgloss.NewStyle().Foreground(accent).Bold(true).Render(percentText), muted.Render("of limit used"))
	}
	rightWidth := max(1, innerWidth-leftWidth-4)
	if innerWidth < 56 {
		rightWidth = max(1, innerWidth-2)
	}
	if limit.latest > 0 && !limit.suppressPercent && (limit.total == 0 || limit.coverageKnown && limit.coverage == limit.total) {
		right = append(right, k8sUsageBar(metric.latest, limit.latest, rightWidth, accent))
	}
	if innerWidth >= 56 {
		rows := strings.Split(content, "\n")
		for index, row := range right {
			if index >= len(rows) {
				rows = append(rows, "")
			}
			if row != "" {
				rows[index] += strings.Repeat(" ", max(2, leftWidth-lipgloss.Width(rows[index])+2)) + row
			}
		}
		content = strings.Join(rows, "\n")
	} else {
		content += "\n\n" + strings.Join(right, "\n")
	}
	return lipgloss.NewStyle().Width(width-2).Padding(0, 1).Border(lipgloss.RoundedBorder()).BorderForeground(p.Border).Render(label + "\n" + content)
}

func k8sLargeNumber(number string) string {
	if k8sNumberFont == nil {
		return number
	}
	options := figlet4go.NewRenderOptions()
	options.FontName = "thin_digits"
	rendered, err := k8sNumberFont.RenderOpts(number, options)
	if err != nil {
		return number
	}
	lines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func k8sUsageBar(usage, limit float64, width int, color lipgloss.Color) string {
	eighths := int(math.Round(usage / limit * float64(width*8)))
	if usage > 0 && eighths == 0 {
		eighths = 1
	}
	eighths = min(width*8, max(0, eighths))
	full, partial := eighths/8, eighths%8
	fill := strings.Repeat("█", full)
	if partial > 0 {
		fill += []string{"", "▏", "▎", "▍", "▌", "▋", "▊", "▉"}[partial]
	}
	remaining := width - full
	if partial > 0 {
		remaining--
	}
	return lipgloss.NewStyle().Foreground(color).Render(fill) +
		lipgloss.NewStyle().Foreground(ui.Active.Mute).Render(strings.Repeat("░", remaining))
}

func deploymentChart(name string, signals map[string]k8sPodMetric, pods []string, mode string, perPod bool, span string, end time.Time, width int, cpu bool, location *time.Location) string {
	if cpu {
		return k8sResourceChart(name, signals, pods, mode, perPod, span, end, width, "CPU", 1, true, location)
	}
	return k8sResourceChart(name, signals, pods, mode, perPod, span, end, width, "MiB", 1<<20, true, location)
}

func podChart(name string, metric k8sPodMetric, pod, span string, end time.Time, width int, cpu bool, location *time.Location) string {
	if cpu {
		return k8sResourceChart(name, map[string]k8sPodMetric{pod: metric}, []string{pod}, "total", true, span, end, width, "CPU", 1, false, location)
	}
	return k8sResourceChart(name, map[string]k8sPodMetric{pod: metric}, []string{pod}, "total", true, span, end, width, "MiB", 1<<20, false, location)
}

// k8sResourceChart draws real samples, either per pod or as one aggregate.
func k8sResourceChart(name string, signals map[string]k8sPodMetric, pods []string, mode string, perPod bool, span string, end time.Time, width int, unit string, scale float64, byPod bool, location *time.Location) string {
	p := ui.Active
	if end.IsZero() {
		end = time.Now()
	}
	start := end
	if duration, err := time.ParseDuration(span); err == nil {
		start = end.Add(-duration)
	} else if parsed, err := parseTimeStr(span); err == nil {
		start = parsed
	}
	innerWidth := max(24, width-4)
	chartHeight := 15
	type resourceSeries struct {
		name   string
		metric k8sPodMetric
		color  lipgloss.Color
	}
	colors := []lipgloss.Color{p.Accent, p.Active, p.Number, p.String, p.Warn}
	var series []resourceSeries
	if perPod {
		for i, pod := range pods {
			if metric := signals[pod]; !metric.at.IsZero() {
				color := colors[i%len(colors)]
				if pod == "5xx errors" {
					color = p.Err
				}
				series = append(series, resourceSeries{pod, metric, color})
			}
		}
	} else if metric := aggregateK8sMetric(signals, pods, mode); !metric.at.IsZero() {
		series = append(series, resourceSeries{mode, metric, p.Accent})
	}
	var metricEnd time.Time
	for _, signal := range series {
		if signal.metric.windowEnd.After(metricEnd) {
			metricEnd = signal.metric.windowEnd
		}
	}
	if !metricEnd.IsZero() {
		end = metricEnd
	}
	if duration, err := time.ParseDuration(span); err == nil {
		start = end.Add(-duration)
	}
	title := strings.ToUpper(name) + "  /  " + unit
	if unit == "CPU" {
		title = "CPU USAGE  /  CPU"
	}
	if byPod {
		title += "  /  BY POD"
	}
	header := lipgloss.NewStyle().Foreground(p.Accent).Bold(true).Render(title)
	rangeLabel := lipgloss.NewStyle().Foreground(p.Mute).Render(start.In(location).Format("03:04 PM") + "  →  " + end.In(location).Format("03:04 PM") + "  (" + span + ") " + location.String())
	if lipgloss.Width(header)+2+lipgloss.Width(rangeLabel) <= innerWidth {
		header += strings.Repeat(" ", innerWidth-lipgloss.Width(header)-lipgloss.Width(rangeLabel)) + rangeLabel
	} else {
		header += "\n" + rangeLabel
	}
	if len(series) == 0 {
		empty := lipgloss.NewStyle().Width(innerWidth).Height(chartHeight).Align(lipgloss.Center).AlignVertical(lipgloss.Center).Foreground(p.Mute).Render("No data")
		return lipgloss.NewStyle().Width(width-2).Padding(0, 1).Border(lipgloss.RoundedBorder()).BorderForeground(p.Border).Render(header + "\n" + empty)
	}
	low, high := math.Inf(1), math.Inf(-1)
	for _, s := range series {
		for _, value := range s.metric.values {
			low, high = min(low, value/scale), max(high, value/scale)
		}
	}
	padding := max((high-low)*0.12, high*0.04)
	if unit == "CPU" {
		low = 0
	} else {
		low = max(0, low-padding)
	}
	high += padding
	if high <= low {
		high = low + 1
	}
	axis := lipgloss.NewStyle().Foreground(p.Faint)
	chart := timeserieslinechart.New(
		innerWidth, chartHeight,
		timeserieslinechart.WithAxesStyles(axis, axis),
		timeserieslinechart.WithTimeRange(start, end),
		timeserieslinechart.WithYRange(low, high),
		timeserieslinechart.WithXYSteps(max(12, innerWidth/3), 4),
		timeserieslinechart.WithXLabelFormatter(func(_ int, value float64) string {
			return time.Unix(int64(value), 0).In(location).Format("03:04 PM")
		}),
		timeserieslinechart.WithYLabelFormatter(func(_ int, value float64) string {
			switch {
			case unit == "CPU":
				return fmt.Sprintf("%.4f", value)
			case value < 10:
				return fmt.Sprintf("%.1f", value)
			default:
				return fmt.Sprintf("%.0f", value)
			}
		}),
	)
	var legend []string
	for _, s := range series {
		for run, segment := range k8sChartSegments(s.metric, start, end, scale) {
			dataset := fmt.Sprintf("%s/%d", s.name, run)
			chart.SetDataSetStyle(dataset, lipgloss.NewStyle().Foreground(s.color))
			for _, point := range segment {
				chart.PushDataSet(dataset, point)
			}
		}
		legend = append(legend, lipgloss.NewStyle().Foreground(s.color).Render("● ")+lipgloss.NewStyle().Foreground(p.Mute).Render(s.name))
	}
	chart.SetTimeRange(start, end)
	chart.SetViewTimeRange(start, end)
	chart.SetYRange(low, high)
	chart.SetViewYRange(low, high)
	chart.DrawBrailleAll()
	body := []string{header, strings.TrimRight(chart.View(), "\n")}
	if len(legend) > 1 {
		columnWidth := max(8, (innerWidth-2)/2)
		for i := 0; i < len(legend); i += 2 {
			row := lipgloss.NewStyle().Width(columnWidth).MaxWidth(columnWidth).Render(legend[i])
			if i+1 < len(legend) {
				row = lipgloss.JoinHorizontal(lipgloss.Top, row, "  ", lipgloss.NewStyle().Width(columnWidth).MaxWidth(columnWidth).Render(legend[i+1]))
			}
			body = append(body, row)
		}
	} else {
		body = append(body, legend...)
	}
	return lipgloss.NewStyle().Width(width-2).Padding(0, 1).Border(lipgloss.RoundedBorder()).BorderForeground(p.Border).Render(strings.Join(body, "\n"))
}

// k8sChartSegments breaks the line where samples are missing for too long.
func k8sChartSegments(metric k8sPodMetric, start, end time.Time, scale float64) [][]timeserieslinechart.TimePoint {
	var points []timeserieslinechart.TimePoint
	for i, at := range metric.times {
		if i < len(metric.values) && !at.Before(start) && !at.After(end) {
			points = append(points, timeserieslinechart.TimePoint{Time: at, Value: metric.values[i] / scale})
		}
	}
	sort.SliceStable(points, func(i, j int) bool { return points[i].Time.Before(points[j].Time) })
	var unique []timeserieslinechart.TimePoint
	for _, point := range points {
		if len(unique) > 0 && point.Time.Equal(unique[len(unique)-1].Time) {
			unique[len(unique)-1] = point
		} else {
			unique = append(unique, point)
		}
	}
	if len(unique) == 0 {
		return nil
	}
	var intervals []time.Duration
	for i := 1; i < len(unique); i++ {
		intervals = append(intervals, unique[i].Time.Sub(unique[i-1].Time))
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i] < intervals[j] })
	maxGap := time.Duration(0)
	if len(intervals) > 0 {
		maxGap = 3 * intervals[(len(intervals)-1)/2]
	}
	segments := [][]timeserieslinechart.TimePoint{{unique[0]}}
	for i := 1; i < len(unique); i++ {
		if unique[i].Time.Sub(unique[i-1].Time) > maxGap {
			segments = append(segments, nil)
		}
		last := len(segments) - 1
		segments[last] = append(segments[last], unique[i])
	}
	return segments
}

// fetchK8sDeploymentHTTP reads request, 5xx, and duration signals when available.
func fetchK8sDeploymentHTTP(request k8sDeploymentRequest) (map[string]k8sPodMetric, map[string]k8sPodMetric, map[string]k8sPodMetric) {
	if request.PodNames != nil && len(request.PodNames) == 0 {
		return nil, nil, nil
	}
	if request.windowEnd.IsZero() {
		var err error
		request.windowStart, request.windowEnd, err = k8sMetricWindow(request.From)
		if err != nil {
			return nil, nil, nil
		}
	}
	catalog, err := fetchK8sMetricCatalog(k8sPodRequest{
		Profile: request.Profile, client: request.client, ctx: request.ctx, Mapping: request.Mapping, Context: request.Context,
		Namespace: request.Namespace, From: request.From, windowStart: request.windowStart, windowEnd: request.windowEnd,
	}, k8sDeploymentSelector(request, ""))
	if err != nil {
		return nil, nil, nil
	}
	selected := catalog.requestCountByPod()
	if len(selected) == 0 {
		return nil, nil, nil
	}
	rate := func(selector string) string {
		return "sum by (\"k8s.pod.name\") (rate(" + selector + "[5m]))"
	}
	requests := make(map[string]k8sPodMetric)
	errors := make(map[string]k8sPodMetric)
	var bucketNames []string
	for _, name := range []string{"http.server.request.duration.bucket", "http.server.request.duration_bucket", "http_server_request_duration_seconds_bucket"} {
		if len(catalog[name]) > 0 {
			bucketNames = append(bucketNames, name)
		}
	}
	if len(catalog["http.server.duration.bucket"]) > 0 {
		bucketNames = append(bucketNames, "http.server.duration.bucket")
	}
	selected = make(map[string]string)
	for _, countName := range k8sRequestCountNames {
		if len(catalog[countName]) == 0 {
			continue
		}
		found, err := fetchK8sDeploymentExpression(request, rate(k8sDeploymentSelector(request, countName)))
		if err != nil {
			continue
		}
		for pod, metric := range found {
			previous, exists := requests[pod]
			if !exists || k8sMetricStale(previous) && !k8sMetricStale(metric) || k8sMetricStale(previous) && metric.at.After(previous.at) {
				requests[pod] = metric
				selected[pod] = countName
			}
		}
	}
	for _, countName := range k8sRequestCountNames {
		eligible := make(map[string]bool)
		for _, series := range catalog[countName] {
			if pod := series["k8s.pod.name"]; selected[pod] == countName && len(k8sStatusLabelsForSeries([]map[string]string{series})) > 0 {
				eligible[pod] = true
			}
		}
		if len(eligible) == 0 {
			continue
		}
		labels := k8sStatusLabelsForSeries(catalog[countName])
		selector := func(matcher string) string {
			return strings.TrimSuffix(k8sDeploymentSelector(request, countName), "}") + "," + matcher + "}"
		}
		expression := k8sErrorRateExpression(labels, selector, true)
		failed, err := fetchK8sDeploymentExpression(request, expression)
		if err != nil {
			continue
		}
		for pod, complete := range eligible {
			if !complete {
				continue
			}
			if result, ok := failed[pod]; ok && !result.at.IsZero() {
				result.query = expression
				errors[pod] = result
			}
		}
	}
	if len(requests) == 0 {
		return nil, nil, nil
	}
	if len(bucketNames) == 0 {
		return requests, errors, nil
	}
	return requests, errors, fetchK8sMixedDuration(request, bucketNames, requests)
}

// fetchK8sMixedDuration selects one histogram per pod and timestamp, then normalizes bucket units.
func fetchK8sMixedDuration(request k8sDeploymentRequest, names []string, requestingPods map[string]k8sPodMetric) map[string]k8sPodMetric {
	groups := make(map[int64]map[string]map[string]map[float64]float64)
	podMatcher := regexp.MustCompile("^" + k8sWorkloadPodPattern(request) + "$")
	var sourceQueries []string
	for _, name := range names {
		selector := k8sDeploymentSelector(request, name)
		expression := `sum by ("k8s.pod.name",le) (rate(` + selector + `[5m]))`
		sourceQueries = append(sourceQueries, expression)
		params := url.Values{}
		params.Set("query", expression)
		params.Set("stream", request.Mapping.MetricsDataset)
		params.Set("start", request.windowStart.UTC().Format(time.RFC3339))
		params.Set("end", request.windowEnd.UTC().Format(time.RFC3339))
		params.Set("step", strconv.Itoa(k8sMetricStep(request.windowStart, request.windowEnd)))
		endpoint, err := url.JoinPath(request.Profile.URL, "prometheus/api/v1/query_range")
		if err != nil {
			return nil
		}
		req, err := http.NewRequestWithContext(k8sRequestContext(request.ctx), http.MethodGet, endpoint+"?"+params.Encode(), nil)
		if err != nil {
			return nil
		}
		resp, err := k8sMetricsClient(request.Profile, request.client).DoAuthenticated(req)
		if err != nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}
		var result promqlResponse
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result)
		resp.Body.Close()
		if err != nil || result.Status != "success" {
			continue
		}
		for _, series := range result.Data.Result {
			pod := series.Metric["k8s.pod.name"]
			if !podMatcher.MatchString(pod) {
				continue
			}
			bound, err := strconv.ParseFloat(series.Metric["le"], 64)
			if err != nil {
				continue
			}
			if name != "http.server.duration.bucket" {
				bound *= 1000
			}
			for _, point := range series.Values {
				if len(point) != 2 {
					continue
				}
				stamp, ok := point[0].(float64)
				value, err := strconv.ParseFloat(fmt.Sprint(point[1]), 64)
				if !ok || err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
					continue
				}
				at := int64(stamp)
				if groups[at] == nil {
					groups[at] = make(map[string]map[string]map[float64]float64)
				}
				if groups[at][pod] == nil {
					groups[at][pod] = make(map[string]map[float64]float64)
				}
				if groups[at][pod][name] == nil {
					groups[at][pod][name] = make(map[float64]float64)
				}
				groups[at][pod][name][bound] += value
			}
		}
	}
	buckets := make(map[int64]map[float64]float64, len(groups))
	coverage := make(map[int64]int, len(groups))
	for stamp, pods := range groups {
		chosen := make([]map[float64]float64, 0, len(pods))
		for pod, formats := range pods {
			if _, ok := requestingPods[pod]; !ok {
				continue
			}
			for _, name := range names {
				if buckets := formats[name]; buckets != nil {
					if buckets[math.Inf(1)] > 0 {
						chosen = append(chosen, buckets)
						break
					}
				}
			}
		}
		combined := make(map[float64]float64)
		for _, podBuckets := range chosen {
			for bound := range podBuckets {
				combined[bound] = 0
			}
		}
		for bound := range combined {
			for _, podBuckets := range chosen {
				combined[bound] += k8sCumulativeAt(podBuckets, bound)
			}
		}
		coverage[stamp] = len(chosen)
		buckets[stamp] = combined
	}
	stamps := make([]int64, 0, len(buckets))
	for stamp := range buckets {
		stamps = append(stamps, stamp)
	}
	sort.Slice(stamps, func(i, j int) bool { return stamps[i] < stamps[j] })
	result := make(map[string]k8sPodMetric)
	for _, quantile := range []struct {
		name  string
		value float64
	}{{"p99", .99}, {"p95", .95}, {"p50", .50}} {
		metric := k8sPodMetric{windowStart: request.windowStart, windowEnd: request.windowEnd, sourceQueries: sourceQueries}
		for _, stamp := range stamps {
			value, ok := k8sHistogramQuantile(buckets[stamp], quantile.value)
			if !ok {
				continue
			}
			at := time.Unix(stamp, 0)
			metric.times = append(metric.times, at)
			metric.values = append(metric.values, value)
			metric.at, metric.latest = at, value
			metric.coverage, metric.total = coverage[stamp], len(requestingPods)
		}
		if !metric.at.IsZero() {
			result[quantile.name] = metric
		}
	}
	return result
}

func k8sHistogramQuantile(buckets map[float64]float64, quantile float64) (float64, bool) {
	total := buckets[math.Inf(1)]
	if total <= 0 {
		return 0, false
	}
	var bounds []float64
	for bound := range buckets {
		if !math.IsInf(bound, 0) {
			bounds = append(bounds, bound)
		}
	}
	if len(bounds) == 0 {
		return 0, false
	}
	sort.Float64s(bounds)
	rank := quantile * total
	previousBound, previousCount := 0.0, 0.0
	for _, bound := range bounds {
		count := max(previousCount, buckets[bound])
		if rank <= count {
			if count == previousCount {
				return bound, true
			}
			return previousBound + (bound-previousBound)*(rank-previousCount)/(count-previousCount), true
		}
		previousBound, previousCount = bound, count
	}
	return bounds[len(bounds)-1], true
}

func k8sCumulativeAt(buckets map[float64]float64, target float64) float64 {
	if value, ok := buckets[target]; ok {
		return value
	}
	var bounds []float64
	for bound := range buckets {
		if !math.IsInf(bound, 0) {
			bounds = append(bounds, bound)
		}
	}
	sort.Float64s(bounds)
	previousBound, previousCount := 0.0, 0.0
	for _, bound := range bounds {
		count := max(previousCount, buckets[bound])
		if target < bound {
			if bound == previousBound {
				return count
			}
			return previousCount + (count-previousCount)*(target-previousBound)/(bound-previousBound)
		}
		previousBound, previousCount = bound, count
	}
	return previousCount
}

func k8sCoveredErrorPercentage(errors, requests map[string]k8sPodMetric, pods []string) k8sPodMetric {
	if len(pods) == 0 {
		return k8sPodMetric{}
	}
	readings := func(metric k8sPodMetric) map[int64]float64 {
		values := make(map[int64]float64, len(metric.times))
		for i, at := range metric.times {
			if i < len(metric.values) {
				values[at.Unix()] = metric.values[i]
			}
		}
		return values
	}
	stampSet := make(map[int64]bool)
	for _, pod := range pods {
		for _, at := range errors[pod].times {
			stampSet[at.Unix()] = true
		}
	}
	stamps := make([]int64, 0, len(stampSet))
	for stamp := range stampSet {
		stamps = append(stamps, stamp)
	}
	sort.Slice(stamps, func(i, j int) bool { return stamps[i] < stamps[j] })
	errorValues, requestValues := make(map[string]map[int64]float64), make(map[string]map[int64]float64)
	for _, pod := range pods {
		errorValues[pod], requestValues[pod] = readings(errors[pod]), readings(requests[pod])
	}
	result := k8sPodMetric{windowEnd: requests[pods[0]].windowEnd, windowStart: requests[pods[0]].windowStart}
	for _, stamp := range stamps {
		totalErrors, totalRequests, complete := 0.0, 0.0, true
		for _, pod := range pods {
			failure, hasError := errorValues[pod][stamp]
			request, hasRequest := requestValues[pod][stamp]
			if !hasRequest {
				continue
			}
			if !hasError {
				complete = false
				break
			}
			totalErrors += failure
			totalRequests += request
		}
		if !complete || totalRequests <= 0 {
			continue
		}
		at := time.Unix(stamp, 0)
		value := totalErrors / totalRequests * 100
		result.times, result.values = append(result.times, at), append(result.values, value)
		result.latest, result.at = value, at
	}
	return result
}

// deploymentRequestSection shows HTTP charts only when request data exists.
func deploymentRequestSection(m k8sDeploymentModel, pods []string, width int) []string {
	if len(m.data.requests) == 0 {
		return nil
	}
	requests := aggregateK8sMetric(m.data.requests, pods, "total")
	if requests.at.IsZero() {
		return nil
	}
	p := ui.Active
	lines := []string{"", lipgloss.NewStyle().Foreground(p.Text).Bold(true).Render("REQUESTS") + "  " + lipgloss.NewStyle().Foreground(p.Mute).Render("HTTP server metrics"), ""}
	type stat struct {
		label, value, unit string
		metric             k8sPodMetric
		color              lipgloss.Color
	}
	stats := []stat{{"Requests per second", fmt.Sprintf("%.2f", requests.latest), "req/s", requests, p.Accent}}
	requestSignals := map[string]k8sPodMetric{"requests": requests}
	requestNames := []string{"requests"}
	if len(m.data.errors) > 0 {
		var covered []string
		for _, pod := range pods {
			if _, ok := m.data.errors[pod]; ok {
				if _, ok := m.data.requests[pod]; ok {
					covered = append(covered, pod)
				}
			}
		}
		errors := aggregateK8sMetric(m.data.errors, covered, "total")
		if !errors.at.IsZero() {
			percentage := k8sCoveredErrorPercentage(m.data.errors, m.data.requests, covered)
			label := "5xx errors"
			if len(covered) < len(m.data.requests) {
				label += fmt.Sprintf(" (%d/%d pods)", len(covered), len(m.data.requests))
			}
			if !percentage.at.IsZero() {
				stats = append(stats, stat{label, fmt.Sprintf("%.2f", percentage.latest), "%", percentage, p.Err})
			}
			requestSignals["5xx errors"] = errors
			requestNames = append(requestNames, "5xx errors")
		}
	}
	if p95, ok := m.data.duration["p95"]; ok {
		label := "Duration p95"
		if p95.total > 0 && p95.coverage < p95.total {
			label += fmt.Sprintf(" (%d/%d pods)", p95.coverage, p95.total)
		}
		stats = append(stats, stat{label, fmt.Sprintf("%.1f", p95.latest), "ms", p95, p.Active})
	}
	columns := make([]string, 0, len(stats))
	columnWidth := max(1, (width-2*(len(stats)-1))/len(stats))
	if width < 90 {
		columnWidth = width
	}
	for _, item := range stats {
		reading := lipgloss.JoinHorizontal(
			lipgloss.Bottom,
			lipgloss.NewStyle().Foreground(item.color).Bold(true).Render(k8sLargeNumber(item.value)),
			" "+lipgloss.NewStyle().Foreground(p.Text).Render(item.unit),
		)
		if lipgloss.Width(reading) > columnWidth {
			reading = lipgloss.NewStyle().Foreground(item.color).Bold(true).Render(item.value) + " " + item.unit
		}
		label := item.label
		if k8sMetricStale(item.metric) {
			label += " (stale)"
		}
		content := lipgloss.NewStyle().Foreground(p.Mute).Render(label) + "\n" + reading
		if len(item.metric.values) > 1 {
			content += "\n\n" + lipgloss.NewStyle().Foreground(item.color).Render(k8sSparkline(item.metric.values, min(36, max(1, columnWidth-2))))
		}
		columns = append(columns, lipgloss.NewStyle().Width(columnWidth).MaxWidth(columnWidth).Render(content))
	}
	if width >= 90 {
		lines = append(lines, strings.Split(lipgloss.JoinHorizontal(lipgloss.Top, intersperseK8sColumns(columns)...), "\n")...)
	} else {
		for _, column := range columns {
			lines = append(lines, strings.Split(column, "\n")...)
		}
	}
	lines = append(lines, "")
	chartWidth := width
	if len(m.data.duration) > 0 && width >= 88 {
		chartWidth = (width - 2) / 2
	}
	requestChart := k8sResourceChart("Requests", requestSignals, requestNames, "total", true, m.request.From, m.data.updatedAt, chartWidth, "req/s", 1, false, k8sDashboardLocation(m.showIST))
	if m.showQueries {
		queries := k8sDeploymentQueries(m)
		requestChart = appendK8sPromQLPanels(requestChart, chartWidth, queries, k8sPromQLSelectedIndex(queries, m.querySelection), "Requests/s", "5xx errors/s")
	}
	charts := []string{requestChart}
	if len(m.data.duration) > 0 {
		durationWidth := width
		if width >= 88 {
			durationWidth = width - chartWidth - 2
		}
		durationChart := k8sResourceChart("Duration", m.data.duration, []string{"p99", "p95", "p50"}, "total", true, m.request.From, m.data.updatedAt, durationWidth, "ms", 1, false, k8sDashboardLocation(m.showIST))
		if m.showQueries {
			queries := k8sDeploymentQueries(m)
			durationChart = appendK8sPromQLPanels(durationChart, durationWidth, queries, k8sPromQLSelectedIndex(queries, m.querySelection), "Duration p99", "Duration p95", "Duration p50", "Duration buckets 1", "Duration buckets 2", "Duration buckets 3", "Duration buckets 4")
		}
		charts = append(charts, durationChart)
	}
	return appendDeploymentPanels(lines, charts, width)
}

func intersperseK8sColumns(columns []string) []string {
	if len(columns) == 0 {
		return nil
	}
	parts := make([]string, 0, 2*len(columns)-1)
	for i, column := range columns {
		if i > 0 {
			parts = append(parts, "  ")
		}
		parts = append(parts, column)
	}
	return parts
}
