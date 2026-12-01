package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/parseablehq/pb/pkg/config"
	internalHTTP "github.com/parseablehq/pb/pkg/http"
)

func k8sRequestContext(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func k8sMetricsClient(profile config.Profile, existing *internalHTTP.HTTPClient) *internalHTTP.HTTPClient {
	if existing != nil {
		return existing
	}
	client := internalHTTP.DefaultClient(&profile)
	return &client
}

func reloadK8sMetricsClient(profileName string) (config.Profile, *internalHTTP.HTTPClient, error) {
	conf, err := config.ReadConfigFromFile()
	if err != nil {
		return config.Profile{}, nil, err
	}
	profile, ok := conf.Profiles[profileName]
	if !ok {
		return config.Profile{}, nil, fmt.Errorf("pb profile %q no longer exists", profileName)
	}
	return profile, k8sMetricsClient(profile, nil), nil
}

// k8sMetricCatalog maps available metric names to their label sets.
type k8sMetricCatalog map[string][]map[string]string

// Request counters are ordered from OpenTelemetry histograms to common Prometheus counters.
var k8sRequestCountNames = []string{
	"http.server.request.duration.count",
	"http.server.request.duration_count",
	"http_server_request_duration_seconds_count",
	"http_server_requests_total",
	"http_requests_total",
	"http.server.duration.count",
}

var k8sStatusLabels = []string{"http.response.status_code", "http.status_code", "status_code", "http_status_code", "status"}

func k8sStatusLabelsForSeries(series []map[string]string) []string {
	var labels []string
	for _, label := range k8sStatusLabels {
		for _, item := range series {
			if _, ok := item[label]; ok {
				labels = append(labels, label)
				break
			}
		}
	}
	return labels
}

func k8sErrorRateExpression(labels []string, selector func(string) string, byPod bool) string {
	return k8sStatusRateExpression(labels, selector, `5..`, byPod)
}

func k8sStatusRateExpression(labels []string, selector func(string) string, pattern string, byPod bool) string {
	parts := make([]string, 0, len(labels))
	for _, label := range labels {
		parts = append(parts, "rate("+selector(strconv.Quote(label)+`=~`+strconv.Quote(pattern))+"[5m])")
	}
	inner := strings.Join(parts, " or ")
	if byPod {
		return `sum by ("k8s.pod.name") (` + inner + `)`
	}
	return "sum(" + inner + ")"
}

func k8sMetricStale(metric k8sPodMetric) bool {
	if metric.at.IsZero() || metric.windowEnd.IsZero() {
		return false
	}
	threshold := 5 * time.Minute
	if !metric.windowStart.IsZero() {
		threshold = max(threshold, 2*time.Duration(k8sMetricStep(metric.windowStart, metric.windowEnd))*time.Second)
	}
	return metric.windowEnd.Sub(metric.at) > threshold
}

type k8sPodExtraMetrics struct {
	cpuRequest, cpuLimit       k8sPodMetric
	memoryRequest, memoryLimit k8sPodMetric
	requests, errors, latency  k8sPodMetric
	latencyTitle               string
}

func k8sMetricWindow(from string) (time.Time, time.Time, error) {
	end := time.Now().UTC().Truncate(30 * time.Second)
	if duration, err := time.ParseDuration(from); err == nil {
		if duration <= 0 {
			return time.Time{}, time.Time{}, fmt.Errorf("time range must start before now")
		}
		return end.Add(-duration), end, nil
	}
	start, err := parseTimeStr(from)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if !start.Before(end) {
		return time.Time{}, time.Time{}, fmt.Errorf("time range must start before the current metric window")
	}
	return start.UTC(), end, nil
}

func k8sMetricStep(start, end time.Time) int {
	// Match the usual pod sample cadence and keep longer ranges below 360 points.
	seconds := int(math.Ceil(end.Sub(start).Seconds()/360/15)) * 15
	return max(30, seconds)
}

// fetchK8sPodMetricCatalog checks which signals exist before querying them.
func fetchK8sPodMetricCatalog(request k8sPodRequest) (k8sMetricCatalog, error) {
	return fetchK8sMetricCatalog(request, k8sPodSelector(request, "", ""))
}

func fetchK8sMetricCatalog(request k8sPodRequest, selector string) (k8sMetricCatalog, error) {
	return fetchK8sMetricCatalogNames(request, selector, k8sCatalogMetricNames())
}

func fetchK8sMetricCatalogNames(request k8sPodRequest, selector string, names []string) (k8sMetricCatalog, error) {
	start, end := request.windowStart, request.windowEnd
	if end.IsZero() {
		var err error
		start, end, err = k8sMetricWindow(request.From)
		if err != nil {
			return nil, err
		}
	}
	params := url.Values{}
	params.Set("stream", request.Mapping.MetricsDataset)
	params.Set("start", start.UTC().Format(time.RFC3339))
	params.Set("end", end.UTC().Format(time.RFC3339))
	for _, name := range names {
		params.Add("match[]", strings.Replace(selector, "{", "{"+strconv.Quote(name)+",", 1))
	}
	endpoint, err := url.JoinPath(request.Profile.URL, "prometheus/api/v1/series")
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
		return nil, fmt.Errorf("metric catalog failed: %s: %s", resp.Status, preview)
	}
	var result struct {
		Status string              `json:"status"`
		Data   []map[string]string `json:"data"`
		Error  string              `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode metric catalog: %w", err)
	}
	if result.Status == "error" {
		return nil, fmt.Errorf("metric catalog failed: %s", result.Error)
	}
	catalog := make(k8sMetricCatalog)
	for _, series := range result.Data {
		if name := series["__name__"]; name != "" {
			catalog[name] = append(catalog[name], series)
		}
	}
	return catalog, nil
}

func k8sCatalogMetricNames() []string {
	return append(append([]string{}, k8sRequestCountNames...),
		"k8s.container.cpu.usage", "k8s.container.memory.usage", "k8s.container.cpu_request", "k8s.container.cpu_limit", "k8s.container.memory_request", "k8s.container.memory_limit",
		"http.server.request.duration.bucket", "http.server.request.duration_bucket",
		"http_server_request_duration_seconds_bucket", "http.server.duration.bucket", "http.server.request.duration.sum",
		"http.server.request.duration_sum", "http_server_request_duration_seconds_sum", "http.server.duration.sum")
}

func (catalog k8sMetricCatalog) first(names ...string) string {
	for _, name := range names {
		if len(catalog[name]) > 0 {
			return name
		}
	}
	return ""
}

// requestCountByPod picks one counter per pod so different exporters can coexist.
func (catalog k8sMetricCatalog) requestCountByPod() map[string]string {
	selected := make(map[string]string)
	for _, name := range k8sRequestCountNames {
		for _, series := range catalog[name] {
			pod := series["k8s.pod.name"]
			if pod != "" && selected[pod] == "" {
				selected[pod] = name
			}
		}
	}
	return selected
}

// fetchK8sPodExtras loads optional resource, network, and HTTP metrics.
func fetchK8sPodExtras(request k8sPodRequest) (k8sPodExtraMetrics, error) {
	var extra k8sPodExtraMetrics
	catalog, err := fetchK8sPodMetricCatalog(request)
	if err != nil {
		extra.cpuRequest.err, extra.cpuLimit.err = err, err
		extra.memoryRequest.err, extra.memoryLimit.err = err, err
		return extra, err
	}
	var group sync.WaitGroup
	for _, task := range []struct {
		name string
		into *k8sPodMetric
	}{
		{catalog.first("k8s.container.cpu_request"), &extra.cpuRequest},
		{catalog.first("k8s.container.cpu_limit"), &extra.cpuLimit},
		{catalog.first("k8s.container.memory_request"), &extra.memoryRequest},
		{catalog.first("k8s.container.memory_limit"), &extra.memoryLimit},
	} {
		if task.name == "" {
			continue
		}
		group.Add(1)
		go func() {
			defer group.Done()
			metric, err := fetchK8sPodMetric(request, task.name)
			metric.err = err
			*task.into = metric
		}()
	}
	group.Wait()
	for _, item := range []struct {
		metric *k8sPodMetric
		usage  string
		limit  string
	}{
		{&extra.cpuLimit, "k8s.container.cpu.usage", "k8s.container.cpu_limit"},
		{&extra.memoryLimit, "k8s.container.memory.usage", "k8s.container.memory_limit"},
	} {
		complete := k8sContainerLimitCoverage(catalog, item.usage, item.limit)
		item.metric.total, item.metric.coverageKnown = 1, complete != nil
		if complete[request.Pod] {
			item.metric.coverage = 1
		}
	}

	countName := ""
	for _, name := range k8sRequestCountNames {
		if len(catalog[name]) == 0 {
			continue
		}
		metric, queryErr := fetchK8sRate(request, name, "")
		if queryErr != nil || metric.at.IsZero() {
			continue
		}
		if countName == "" || metric.at.After(extra.requests.at) {
			extra.requests, countName = metric, name
		}
		if !k8sMetricStale(metric) {
			extra.requests, countName = metric, name
			break
		}
	}
	if labels := k8sStatusLabelsForSeries(catalog[countName]); !extra.requests.at.IsZero() && len(labels) > 0 {
		selector := func(matcher string) string {
			return k8sPodSelector(request, countName, matcher)
		}
		expression := k8sErrorRateExpression(labels, selector, false)
		metric, queryErr := fetchK8sPodMetricExpression(request, expression)
		if queryErr == nil {
			extra.errors = metric
			extra.errors.query = expression
		}
	}
	for _, bucketName := range []string{
		"http.server.request.duration.bucket", "http.server.request.duration_bucket",
		"http_server_request_duration_seconds_bucket", "http.server.duration.bucket",
	} {
		if len(catalog[bucketName]) == 0 {
			continue
		}
		expression := "histogram_quantile(0.95, sum by (le) (rate(" + k8sPodSelector(request, bucketName, "") + "[5m])))"
		if !strings.Contains(bucketName, "http.server.duration") {
			expression = "(" + expression + ") * 1000"
		}
		candidate, err := fetchK8sPodMetricExpression(request, expression)
		if err == nil && !candidate.at.IsZero() && (extra.latency.at.IsZero() || k8sMetricStale(extra.latency) && candidate.at.After(extra.latency.at)) {
			extra.latency = candidate
			extra.latencyTitle = "Latency p95"
		}
		if !k8sMetricStale(extra.latency) && !extra.latency.at.IsZero() {
			break
		}
	}
	if extra.latency.at.IsZero() || k8sMetricStale(extra.latency) {
		for _, sumName := range []string{
			"http.server.request.duration.sum", "http.server.request.duration_sum",
			"http_server_request_duration_seconds_sum", "http.server.duration.sum",
		} {
			durationCountName := strings.TrimSuffix(sumName, "sum") + "count"
			if catalog.first(sumName) == "" || catalog.first(durationCountName) == "" {
				continue
			}
			expression := "sum(rate(" + k8sPodSelector(request, sumName, "") + "[5m])) / sum(rate(" + k8sPodSelector(request, durationCountName, "") + "[5m]))"
			if !strings.Contains(sumName, "http.server.duration") {
				expression = "(" + expression + ") * 1000"
			}
			candidate, err := fetchK8sPodMetricExpression(request, expression)
			if err == nil && !candidate.at.IsZero() && (extra.latency.at.IsZero() || k8sMetricStale(extra.latency) && candidate.at.After(extra.latency.at)) {
				extra.latency = candidate
				extra.latencyTitle = "Latency avg"
			}
			if !k8sMetricStale(extra.latency) && !extra.latency.at.IsZero() {
				break
			}
		}
	}
	return extra, nil
}

func fetchK8sRate(request k8sPodRequest, name, matcher string) (k8sPodMetric, error) {
	expression := "sum(rate(" + k8sPodSelector(request, name, matcher) + "[5m]))"
	return fetchK8sPodMetricExpression(request, expression)
}
