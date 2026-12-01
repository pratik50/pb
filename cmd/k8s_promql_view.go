// Copyright (c) 2024 Parseable, Inc
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package cmd

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/atotto/clipboard"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/parseablehq/pb/pkg/config"
	"github.com/parseablehq/pb/pkg/model"
	"github.com/parseablehq/pb/pkg/ui"
)

type k8sPromQLItem struct {
	label       string
	query       string
	windowStart time.Time
	windowEnd   time.Time
}

type k8sPromQLCopiedMsg struct {
	label string
	err   error
}

type k8sPromQLEditorClosedMsg struct{ err error }

// k8sPromQLEditor runs the existing PromQL TUI while the dashboard releases the terminal.
type k8sPromQLEditor struct {
	profileName, dataset, from, query string
	windowStart, windowEnd            time.Time
	input                             io.Reader
	output                            io.Writer
}

func (e *k8sPromQLEditor) SetStdin(input io.Reader)   { e.input = input }
func (e *k8sPromQLEditor) SetStdout(output io.Writer) { e.output = output }
func (e *k8sPromQLEditor) SetStderr(io.Writer)        {}

func (e *k8sPromQLEditor) Run() error {
	conf, err := config.ReadConfigFromFile()
	if err != nil {
		return err
	}
	profile, ok := conf.Profiles[e.profileName]
	if !ok {
		return fmt.Errorf("pb profile %q no longer exists", e.profileName)
	}
	start, end := e.windowStart, e.windowEnd
	if start.IsZero() || end.IsZero() {
		start, end, err = k8sMetricWindow(e.from)
		if err != nil {
			return err
		}
	}
	step := strconv.Itoa(k8sMetricStep(start, end)) + "s"
	program := tea.NewProgram(model.NewPromqlModel(profile, e.query, start, end, step, e.dataset, false),
		tea.WithAltScreen(), tea.WithInput(e.input), tea.WithOutput(e.output))
	_, err = program.Run()
	return err
}

func openK8sPromQLEditor(profileName, dataset, from string, item k8sPromQLItem) tea.Cmd {
	return tea.Exec(&k8sPromQLEditor{profileName: profileName, dataset: dataset, from: from, query: item.query, windowStart: item.windowStart, windowEnd: item.windowEnd},
		func(err error) tea.Msg { return k8sPromQLEditorClosedMsg{err: err} })
}

func copyK8sPromQL(item k8sPromQLItem) tea.Cmd {
	return func() tea.Msg {
		return k8sPromQLCopiedMsg{label: item.label, err: clipboard.WriteAll(item.query)}
	}
}

func selectedK8sPromQL(items []k8sPromQLItem, index int) k8sPromQLItem {
	if len(items) == 0 {
		return k8sPromQLItem{}
	}
	return items[index%len(items)]
}

func k8sPromQLSelectedIndex(items []k8sPromQLItem, index int) int {
	if len(items) == 0 {
		return -1
	}
	return index % len(items)
}

// k8sPodQueries lists the expressions behind readings visible on the pod dashboard.
func k8sPodQueries(m k8sPodModel) []k8sPromQLItem {
	var items []k8sPromQLItem
	for _, entry := range []struct {
		label   string
		metric  k8sPodMetric
		visible bool
	}{
		{"CPU usage", m.cpu, true},
		{"Memory usage", m.memory, true},
		{"Requests/s", m.extra.requests, true},
		{"5xx errors/s", m.extra.errors, true},
		{m.extra.latencyTitle, m.extra.latency, true},
	} {
		if entry.visible && entry.metric.query != "" && (!entry.metric.at.IsZero() || entry.label == "5xx errors/s") {
			items = append(items, k8sPromQLItem{label: entry.label, query: entry.metric.query, windowStart: entry.metric.windowStart, windowEnd: entry.metric.windowEnd})
		}
	}
	return items
}

// k8sDeploymentQueries matches the current workload chart and summary modes.
func k8sDeploymentQueries(m k8sDeploymentModel) []k8sPromQLItem {
	var items []k8sPromQLItem
	for _, entry := range []struct {
		label     string
		metrics   map[string]k8sPodMetric
		visible   bool
		aggregate bool
	}{
		{"CPU usage", m.data.cpu, true, !m.perPod},
		{"Memory usage", m.data.memory, true, !m.perPod},
		{"Requests/s", m.data.requests, true, true},
		{"5xx errors/s", m.data.errors, len(m.data.requests) > 0, true},
	} {
		if !entry.visible {
			continue
		}
		if entry.label == "Requests/s" || entry.label == "5xx errors/s" {
			if item := k8sWorkloadSelectedQuery(m.request, entry.label, entry.metrics, "total"); item.query != "" {
				items = append(items, item)
			}
			continue
		}
		queries := make(map[string]bool)
		for _, metric := range entry.metrics {
			if !metric.at.IsZero() && metric.query != "" {
				queries[metric.query] = true
			}
		}
		var sorted []string
		for query := range queries {
			sorted = append(sorted, query)
		}
		sort.Strings(sorted)
		for _, query := range sorted {
			if entry.aggregate {
				query = k8sAggregatePromQL(query, m.aggregate)
			}
			var windowStart, windowEnd time.Time
			for _, metric := range entry.metrics {
				if metric.query != "" && metric.windowEnd.After(windowEnd) {
					windowEnd = metric.windowEnd
				}
				if metric.query != "" && (windowStart.IsZero() || !metric.windowStart.IsZero() && metric.windowStart.Before(windowStart)) {
					windowStart = metric.windowStart
				}
			}
			items = append(items, k8sPromQLItem{label: entry.label, query: query, windowStart: windowStart, windowEnd: windowEnd})
		}
	}
	if len(m.data.requests) > 0 {
		for _, name := range []string{"p99", "p95", "p50"} {
			metric := m.data.duration[name]
			if !metric.at.IsZero() && metric.query != "" {
				items = append(items, k8sPromQLItem{label: "Duration " + name, query: metric.query, windowStart: metric.windowStart, windowEnd: metric.windowEnd})
			} else if name == "p95" && !metric.at.IsZero() {
				for index, query := range metric.sourceQueries {
					items = append(items, k8sPromQLItem{label: fmt.Sprintf("Duration buckets %d", index+1), query: query, windowStart: metric.windowStart, windowEnd: metric.windowEnd})
				}
			}
		}
	}
	return items
}

// k8sWorkloadHTTPQuery combines only the pod series used by the dashboard total.
func k8sWorkloadSelectedQuery(request k8sDeploymentRequest, label string, metrics map[string]k8sPodMetric, mode string) k8sPromQLItem {
	needle := `"k8s.pod.name"=~"` + escapeK8sPromQLLabel(k8sWorkloadPodPattern(request)) + `"`
	pods := make([]string, 0, len(metrics))
	for pod, metric := range metrics {
		if !metric.at.IsZero() && metric.query != "" {
			pods = append(pods, pod)
		}
	}
	sort.Strings(pods)
	var expressions []string
	var windowStart, windowEnd time.Time
	for _, pod := range pods {
		metric := metrics[pod]
		if !strings.Contains(metric.query, needle) {
			continue
		}
		query := strings.ReplaceAll(metric.query, needle, `"k8s.pod.name"=`+strconv.Quote(pod))
		expressions = append(expressions, "("+query+")")
		if metric.windowEnd.After(windowEnd) {
			windowEnd = metric.windowEnd
		}
		if windowStart.IsZero() || !metric.windowStart.IsZero() && metric.windowStart.Before(windowStart) {
			windowStart = metric.windowStart
		}
	}
	if len(expressions) == 0 {
		return k8sPromQLItem{}
	}
	return k8sPromQLItem{label: label, query: k8sAggregatePromQL(strings.Join(expressions, " or "), mode), windowStart: windowStart, windowEnd: windowEnd}
}

func k8sAggregatePromQL(query, mode string) string {
	if mode == "total" {
		return "sum(" + query + ")"
	}
	return mode + "(" + query + ")"
}

// appendK8sPromQLPanels places each reading's query in its own box.
func appendK8sPromQLPanels(chart string, width int, items []k8sPromQLItem, selected int, labels ...string) string {
	p := ui.Active
	contentWidth := max(1, width-4)
	for _, label := range labels {
		for index, item := range items {
			if item.label != label {
				continue
			}
			active := index == selected
			border := p.Border
			if active {
				border = p.Accent
			}
			lines := []string{lipgloss.NewStyle().Foreground(p.Accent).Bold(active).Render("PROMQL  /  " + item.label)}
			lines = append(lines, wrapK8sPromQL(item.query, contentWidth)...)
			for i, line := range lines {
				lines[i] = line + strings.Repeat(" ", max(0, contentWidth-lipgloss.Width(line)))
			}
			panel := lipgloss.NewStyle().Padding(0, 1).Border(lipgloss.RoundedBorder()).BorderForeground(border).Render(strings.Join(lines, "\n"))
			chart += "\n" + panel
		}
	}
	return chart
}

func wrapK8sPromQL(query string, width int) []string {
	runes := []rune(query)
	var safe []int
	quoted, escaped := false, false
	for index, r := range runes {
		if quoted {
			if escaped {
				escaped = false
			} else if r == '\\' {
				escaped = true
			} else if r == '"' {
				quoted = false
			}
			continue
		}
		if r == '"' {
			quoted = true
		} else if strings.ContainsRune(",{}() ", r) {
			safe = append(safe, index+1)
		}
	}
	var lines []string
	for start := 0; start < len(runes); {
		end := min(start+width, len(runes))
		if end < len(runes) {
			limit := end
			for _, breakAt := range safe {
				if breakAt > start && breakAt <= limit {
					end = breakAt
				}
			}
		}
		lines = append(lines, string(runes[start:end]))
		start = end
	}
	return lines
}
