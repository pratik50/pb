package model

import (
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	table "github.com/evertras/bubble-table/table"
	"github.com/parseablehq/pb/pkg/config"
)

func TestEscapePromQLValue(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "plain value unchanged",
			input: "production",
			want:  "production",
		},
		{
			name:  "double quote escaped",
			input: `foo"bar`,
			want:  `foo\"bar`,
		},
		{
			name:  "backslash escaped",
			input: `foo\bar`,
			want:  `foo\\bar`,
		},
		{
			name:  "newline escaped",
			input: "foo\nbar",
			want:  `foo\nbar`,
		},
		{
			name:  "tab escaped",
			input: "foo\tbar",
			want:  `foo\tbar`,
		},
		{
			name:  "backslash before quote escaped in order",
			input: `fo\"bar`,
			want:  `fo\\\"bar`,
		},
		{
			name:  "empty string unchanged",
			input: "",
			want:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := escapePromQLValue(tt.input)
			if got != tt.want {
				t.Errorf("input %q\ngot  %q\nwant %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestBuildPromqlExpr(t *testing.T) {
	tests := []struct {
		name   string
		metric string
		label  string
		value  string
		want   string
	}{
		{
			name:   "empty metric returns empty",
			metric: "",
			label:  "env",
			value:  "prod",
			want:   "",
		},
		{
			name:   "empty label returns bare metric",
			metric: "http_requests_total",
			label:  "",
			value:  "prod",
			want:   "http_requests_total",
		},
		{
			name:   "(any) label returns bare metric",
			metric: "http_requests_total",
			label:  "(any)",
			value:  "prod",
			want:   "http_requests_total",
		},
		{
			name:   "empty value returns exact empty matcher",
			metric: "http_requests_total",
			label:  "env",
			value:  "",
			want:   `http_requests_total{env=""}`,
		},
		{
			name:   "literal (any) value returns exact matcher",
			metric: "http_requests_total",
			label:  "env",
			value:  "(any)",
			want:   `http_requests_total{env="(any)"}`,
		},
		{
			name:   "plain value builds eq matcher",
			metric: "http_requests_total",
			label:  "env",
			value:  "production",
			want:   `http_requests_total{env="production"}`,
		},
		{
			name:   "value with double quote is escaped",
			metric: "http_requests_total",
			label:  "env",
			value:  `prod"uction`,
			want:   `http_requests_total{env="prod\"uction"}`,
		},
		{
			name:   "value with backslash is escaped",
			metric: "http_requests_total",
			label:  "env",
			value:  `prod\uction`,
			want:   `http_requests_total{env="prod\\uction"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildPromqlExpr(tt.metric, tt.label, tt.value)
			if got != tt.want {
				t.Errorf("metric=%q label=%q value=%q\ngot  %q\nwant %q",
					tt.metric, tt.label, tt.value, got, tt.want)
			}
		})
	}
}

func TestBuilderAddsFiltersWithoutReplacingQuery(t *testing.T) {
	original := `sum(rate(http_requests_total{service="payment"}[5m]))`
	first, err := addBuilderMatcher(original, "http_requests_total", "namespace", "shop")
	if err != nil {
		t.Fatal(err)
	}
	if want := `sum(rate(http_requests_total{service="payment",namespace="shop"}[5m]))`; first != want {
		t.Fatalf("first filter changed query: got %q, want %q", first, want)
	}
	second, err := addBuilderMatcher(first, "http_requests_total", "status", "200")
	if err != nil || second != `sum(rate(http_requests_total{service="payment",namespace="shop",status="200"}[5m]))` {
		t.Fatalf("second filter was not added: %q, %v", second, err)
	}
	replaced, err := addBuilderMatcher(second, "http_requests_total", "service", "orders")
	if err != nil || strings.Count(replaced, `service=`) != 1 || !strings.Contains(replaced, `service="orders"`) {
		t.Fatalf("existing label was not replaced: %q, %v", replaced, err)
	}
}

func TestBuilderEditsQuotedMetricAndKeepsRegexMatcher(t *testing.T) {
	original := `avg({"k8s.pod.cpu.usage","k8s.pod.name"=~"podinfo-[a-z0-9]{5}","k8s.namespace.name"="podinfo"})`
	updated, err := addBuilderMatcher(original, "k8s.pod.cpu.usage", "k8s.cluster.name", "production")
	if err != nil {
		t.Fatal(err)
	}
	if want := `avg({"k8s.pod.cpu.usage","k8s.pod.name"=~"podinfo-[a-z0-9]{5}","k8s.namespace.name"="podinfo","k8s.cluster.name"="production"})`; updated != want {
		t.Fatalf("quoted metric query changed: got %q, want %q", updated, want)
	}
	if got := buildPromqlExpr("k8s.pod.cpu.usage", "k8s.pod.name", "podinfo"); got != `{"k8s.pod.cpu.usage","k8s.pod.name"="podinfo"}` {
		t.Fatalf("dotted names should be quoted: %q", got)
	}
}

func TestBuilderAddsFilterToBareMetric(t *testing.T) {
	for _, test := range []struct{ original, want string }{
		{`http_requests_total`, `http_requests_total{service="payment"}`},
		{`rate(http_requests_total[5m])`, `rate(http_requests_total{service="payment"}[5m])`},
	} {
		got, err := addBuilderMatcher(test.original, "http_requests_total", "service", "payment")
		if err != nil || got != test.want {
			t.Errorf("add to %q: got %q, want %q, err %v", test.original, got, test.want, err)
		}
	}
	if _, err := findBuilderSelector(`foo_total{job="a"} + bar_total{job="b"}`); err == nil {
		t.Fatal("builder should not guess which selector to edit")
	}
	if _, err := findBuilderSelector(`foo_total{job="a"} + bar_total`); err == nil {
		t.Fatal("builder should reject a mixed braced and bare metric query")
	}
	if selector, err := findBuilderSelector(`sum by (pod) (foo_total{job="a"})`); err != nil || selector.metric != "foo_total" {
		t.Fatalf("grouping label should not count as another metric: %+v, %v", selector, err)
	}
}

func TestBuilderKeepsDraftAcrossMultipleFilters(t *testing.T) {
	now := time.Now()
	m := NewPromqlModel(config.Profile{}, `avg({"k8s.pod.cpu.usage","k8s.namespace.name"="podinfo"})`, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheLabels = map[string][]string{"k8s.pod.cpu.usage": {"k8s.namespace.name", "k8s.pod.name", "service.name"}}
	if cmd := m.openBuilderOverlay(); cmd != nil || m.overlay != overlayBuilder || m.builderCol != 1 || m.builderMetric != "k8s.pod.cpu.usage" {
		t.Fatal("builder should open on the existing metric's labels")
	}
	for _, test := range []struct{ label, value string }{{"k8s.pod.name", "payment-0"}, {"service.name", "checkout"}} {
		for index, label := range m.builderLabelsFiltered {
			if label == test.label {
				m.builderLabelsIdx = index
			}
		}
		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		m = updated.(PromqlModel)
		if m.builderCol != 2 {
			t.Fatalf("builder did not move to values for %s", test.label)
		}
		m.builderValues = []string{"(any)", test.value}
		m.builderValuesFiltered = m.builderValues
		m.builderValuesIdx = 1
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		m = updated.(PromqlModel)
		if m.builderCol != 1 || !strings.Contains(m.builderDraft, builderMatcher(test.label, test.value)) {
			t.Fatalf("builder did not keep added filter %s: %q", test.label, m.builderDraft)
		}
	}
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = updated.(PromqlModel)
	if m.overlay != overlayNone || m.query.Value() != m.builderDraft || !strings.Contains(m.query.Value(), `"k8s.namespace.name"="podinfo"`) {
		t.Fatalf("running builder lost existing or new filters: %q", m.query.Value())
	}
	previous := m.query.Value()
	if cmd := m.openBuilderOverlay(); cmd != nil || m.builderCol != 1 || m.builderDraft != previous {
		t.Fatal("reopening builder should keep the query and start at labels")
	}
	m.builderDraft, _ = addBuilderMatcher(m.builderDraft, m.builderMetric, "service.name", "temporary")
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(PromqlModel)
	if m.overlay != overlayNone || m.query.Value() != previous {
		t.Fatal("cancelling builder should leave the editor query unchanged")
	}
}

func TestBuilderKeyboardFlowKeepsAndUpdatesExistingSelector(t *testing.T) {
	now := time.Now()
	original := `sum(rate(http_requests_total{service="payment"}[5m]))`
	m := NewPromqlModel(config.Profile{}, original, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheLabels = map[string][]string{"http_requests_total": {"namespace", "service", "status"}}
	m.cacheValues = map[string]map[string][]string{"http_requests_total": {
		"namespace": {"shop"}, "service": {"orders"}, "status": {"200"},
	}}
	press := func(key tea.KeyType) {
		t.Helper()
		updated, _ := m.Update(tea.KeyMsg{Type: key})
		m = updated.(PromqlModel)
	}
	selectFilter := func(label string) {
		t.Helper()
		if m.builderCol != 1 {
			t.Fatalf("expected labels column, got %d", m.builderCol)
		}
		for i, name := range m.builderLabelsFiltered {
			if name == label {
				m.builderLabelsIdx = i
				break
			}
		}
		if m.builderCurrentLabel() != label {
			t.Fatalf("missing label %q", label)
		}
		press(tea.KeyEnter)
		if m.builderCol != 2 || m.builderCurrentValue() == "(any)" {
			t.Fatalf("expected a real value for %q, got %q", label, m.builderCurrentValue())
		}
		press(tea.KeyEnter)
	}

	press(tea.KeyCtrlB)
	press(tea.KeyEnter)
	if m.overlay != overlayBuilder || m.builderCol != 1 {
		t.Fatalf("Ctrl+B then Enter should open labels for existing query; overlay %d col %d", m.overlay, m.builderCol)
	}
	press(tea.KeyShiftTab)
	press(tea.KeyEnter)
	if m.builderDraft != original {
		t.Fatalf("selecting existing metric erased expression: %q", m.builderDraft)
	}
	selectFilter("namespace")
	first := `sum(rate(http_requests_total{service="payment",namespace="shop"}[5m]))`
	if m.query.Value() != first {
		t.Fatalf("editor should update as soon as value is selected: %q", m.query.Value())
	}
	selectFilter("status")
	second := `sum(rate(http_requests_total{service="payment",namespace="shop",status="200"}[5m]))`
	if m.query.Value() != second {
		t.Fatalf("second filter replaced previous filters: %q", m.query.Value())
	}
	press(tea.KeyEsc)
	if m.query.Value() != original {
		t.Fatalf("Escape should restore original query: %q", m.query.Value())
	}
	press(tea.KeyEnter)
	selectFilter("namespace")
	press(tea.KeyCtrlR)
	if m.overlay != overlayNone || m.query.Value() != first {
		t.Fatalf("run should keep updated query: %q", m.query.Value())
	}
}

func TestBuilderRunUsesSelectedValueWithoutSecondEnter(t *testing.T) {
	now := time.Now()
	m := NewPromqlModel(config.Profile{}, `http_requests_total{service="payment"}`, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheLabels = map[string][]string{"http_requests_total": {"namespace"}}
	m.cacheValues = map[string]map[string][]string{"http_requests_total": {"namespace": {"shop"}}}
	for _, key := range []tea.KeyType{tea.KeyCtrlB, tea.KeyEnter} {
		updated, _ := m.Update(tea.KeyMsg{Type: key})
		m = updated.(PromqlModel)
	}
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(PromqlModel)
	if m.builderCol != 2 {
		t.Fatalf("expected values column, got %d", m.builderCol)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = updated.(PromqlModel)
	if want := `http_requests_total{service="payment",namespace="shop"}`; m.query.Value() != want {
		t.Fatalf("Ctrl+R ignored selected value: got %q want %q", m.query.Value(), want)
	}
}

func TestBuilderSearchAcceptsSpaces(t *testing.T) {
	now := time.Now()
	m := NewPromqlModel(config.Profile{}, "", now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheMetrics = []string{"my metric"}
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	m = updated.(PromqlModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(PromqlModel)
	for _, key := range []tea.KeyMsg{{Type: tea.KeyRunes, Runes: []rune{'m'}}, {Type: tea.KeyRunes, Runes: []rune{'y'}}, {Type: tea.KeySpace, Runes: []rune{' '}}, {Type: tea.KeyRunes, Runes: []rune{'m'}}} {
		updated, _ = m.Update(key)
		m = updated.(PromqlModel)
	}
	if m.builderCol != 0 || m.builderFilter.Value() != "my m" {
		t.Fatalf("space changed the builder column or disappeared from search: column %d, filter %q", m.builderCol, m.builderFilter.Value())
	}
}

func TestBuilderFetchedValuesSelectFirstRealValue(t *testing.T) {
	now := time.Now()
	m := NewPromqlModel(config.Profile{}, `http_requests_total{service="payment"}`, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheLabels = map[string][]string{"http_requests_total": {"namespace"}}
	for _, key := range []tea.KeyType{tea.KeyCtrlB, tea.KeyEnter, tea.KeyEnter} {
		updated, _ := m.Update(tea.KeyMsg{Type: key})
		m = updated.(PromqlModel)
	}
	updated, _ := m.Update(builderValuesMsg{id: m.builderValuesID, metric: "http_requests_total", label: "namespace", items: []string{"shop"}})
	m = updated.(PromqlModel)
	if m.builderCurrentValue() != "shop" {
		t.Fatalf("fetched values should select the first real value, got %q", m.builderCurrentValue())
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(PromqlModel)
	if want := `http_requests_total{service="payment",namespace="shop"}`; m.query.Value() != want {
		t.Fatalf("fetched value did not update existing query: got %q want %q", m.query.Value(), want)
	}
}

func TestBuilderMultipleValuesKeepOtherLabels(t *testing.T) {
	original := `avg({"k8s.pod.memory.usage","k8s.namespace.name"="podinfo"})`
	first, err := addBuilderMatchers(original, "k8s.pod.memory.usage", "k8s.pod.name", []string{"podinfo-c6497595d-bjzj2", "abhijeet-parseable"})
	if err != nil {
		t.Fatal(err)
	}
	want := `avg({"k8s.pod.memory.usage","k8s.namespace.name"="podinfo","k8s.pod.name"=~"^(podinfo-c6497595d-bjzj2|abhijeet-parseable)$"})`
	if first != want {
		t.Fatalf("pod matcher: got %q want %q", first, want)
	}
	second, err := addBuilderMatchers(first, "k8s.pod.memory.usage", "k8s.namespace.name", []string{"podinfo", "minio"})
	if err != nil {
		t.Fatal(err)
	}
	want = `avg({"k8s.pod.memory.usage","k8s.namespace.name"=~"^(podinfo|minio)$","k8s.pod.name"=~"^(podinfo-c6497595d-bjzj2|abhijeet-parseable)$"})`
	if second != want {
		t.Fatalf("namespace matcher: got %q want %q", second, want)
	}
	for _, label := range []string{"k8s.pod.name", "k8s.namespace.name"} {
		if got := builderSelectedValues(second, label, []string{"podinfo-c6497595d-bjzj2", "abhijeet-parseable", "podinfo", "minio"}); len(got) != 2 {
			t.Fatalf("reopening %q should mark both values, got %v", label, got)
		}
	}
}

func TestBuilderMultipleValuesEscapeRegexMetacharacters(t *testing.T) {
	expr, err := addBuilderMatchers(`http_requests_total`, "http_requests_total", "service", []string{`api.v1`, `pay|orders`, `foo(bar)`})
	if err != nil {
		t.Fatal(err)
	}
	selected := builderSelectedValues(expr, "service", []string{`api.v1`, `pay|orders`, `foo(bar)`, `apiXv1`})
	if len(selected) != 3 || selected[`apiXv1`] {
		t.Fatalf("escaped values did not round trip: %q, %v", expr, selected)
	}
	if strings.Count(expr, `service=~`) != 1 {
		t.Fatalf("expected one matcher for service: %q", expr)
	}
}

func TestBuilderKeyboardSelectsTwoValuesForSameLabel(t *testing.T) {
	now := time.Now()
	m := NewPromqlModel(config.Profile{}, `http_requests_total{service="payment"}`, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheLabels = map[string][]string{"http_requests_total": {"namespace", "service"}}
	m.cacheValues = map[string]map[string][]string{"http_requests_total": {"namespace": {"shop", "minio"}}}
	press := func(key tea.KeyType) {
		t.Helper()
		updated, _ := m.Update(tea.KeyMsg{Type: key})
		m = updated.(PromqlModel)
	}
	press(tea.KeyCtrlB)
	press(tea.KeyEnter)
	press(tea.KeyEnter) // namespace
	if m.builderCurrentValue() != "shop" {
		t.Fatalf("expected first namespace value, got %q", m.builderCurrentValue())
	}
	press(tea.KeySpace)
	press(tea.KeyDown)
	press(tea.KeySpace)
	press(tea.KeyEnter)
	want := `http_requests_total{service="payment",namespace=~"^(shop|minio)$"}`
	if m.query.Value() != want {
		t.Fatalf("two values did not update query: got %q want %q", m.query.Value(), want)
	}
	press(tea.KeyCtrlR)
	press(tea.KeyCtrlB)
	press(tea.KeyEnter)
	press(tea.KeyEnter)
	if !m.builderSelectedValues["shop"] || !m.builderSelectedValues["minio"] {
		t.Fatalf("reopened builder lost selected values: %v", m.builderSelectedValues)
	}
	press(tea.KeySpace) // deselect first value
	press(tea.KeyEnter)
	if want := `http_requests_total{service="payment",namespace="minio"}`; m.query.Value() != want {
		t.Fatalf("deselecting a value should keep the other: got %q want %q", m.query.Value(), want)
	}
}

func TestBuilderRemoveLabelKeepsOtherMatchers(t *testing.T) {
	for _, test := range []struct{ original, metric, label, want string }{
		{`http_requests_total{service="payment",namespace=~"^(podinfo|minio)$"}`, "http_requests_total", "namespace", `http_requests_total{service="payment"}`},
		{`http_requests_total{service="payment"}`, "http_requests_total", "service", `http_requests_total`},
		{`avg({"k8s.pod.memory.usage","k8s.pod.name"="podinfo-0","k8s.namespace.name"="podinfo"})`, "k8s.pod.memory.usage", "k8s.pod.name", `avg({"k8s.pod.memory.usage","k8s.namespace.name"="podinfo"})`},
	} {
		got, err := removeBuilderMatcher(test.original, test.metric, test.label)
		if err != nil || got != test.want {
			t.Errorf("remove %q from %q: got %q, want %q, err %v", test.label, test.original, got, test.want, err)
		}
	}
}

func TestBuilderSelectorEdgeCases(t *testing.T) {
	for _, test := range []struct{ original, metric, label, value, want string }{
		{`http_requests_total{env='a,b'}`, "http_requests_total", "service", "payment", `http_requests_total{env='a,b',service="payment"}`},
		{`http_requests_total{env='a}b'}`, "http_requests_total", "service", "payment", `http_requests_total{env='a}b',service="payment"}`},
		{`http_requests_total{env=~` + "`a}b`" + `}`, "http_requests_total", "service", "payment", `http_requests_total{env=~` + "`a}b`" + `,service="payment"}`},
		{`http_requests_total{env="prod",env="stage"}`, "http_requests_total", "env", "dev", `http_requests_total{env="dev"}`},
		{`http_requests_total{env="prod",}`, "http_requests_total", "service", "payment", `http_requests_total{env="prod",service="payment"}`},
		{`{__name__="http_requests_total",env="prod"}`, "http_requests_total", "service", "payment", `{__name__="http_requests_total",env="prod",service="payment"}`},
		{`{env="prod",__name__="http_requests_total"}`, "http_requests_total", "service", "payment", `{env="prod",__name__="http_requests_total",service="payment"}`},
		{`{__name__ = "http_requests_total",env="prod"}`, "http_requests_total", "service", "payment", `{__name__ = "http_requests_total",env="prod",service="payment"}`},
		{`{"metric=name",env="prod"}`, "metric=name", "service", "payment", `{"metric=name",env="prod",service="payment"}`},
		{`http_requests_total {env="prod"}`, "http_requests_total", "service", "payment", `http_requests_total {env="prod",service="payment"}`},
		{`http_requests_total`, "http_requests_total", "service:zone", "x", `http_requests_total{"service:zone"="x"}`},
	} {
		got, err := addBuilderMatcher(test.original, test.metric, test.label, test.value)
		if err != nil || got != test.want {
			t.Errorf("edit %q: got %q, want %q, err %v", test.original, got, test.want, err)
		}
	}
}

func TestBuilderPreservesUnavailableSelectedValues(t *testing.T) {
	expr := `http_requests_total{env=~"^(prod|stage)$"}`
	selected := builderSelectedValues(expr, "env", []string{"prod"})
	if !selected["prod"] || !selected["stage"] {
		t.Fatalf("stored choices lost when current catalog omits one: %v", selected)
	}
}

func TestBuilderDoesNotPreselectPartialRegex(t *testing.T) {
	selected := builderSelectedValues(`http_requests_total{env=~"^(prod|st.*)$"}`, "env", []string{"prod", "stage"})
	if len(selected) != 0 {
		t.Fatalf("partially recognized regex became an incomplete selection: %v", selected)
	}
	quoted := builderSelectedValues(`http_requests_total{"env"="prod"}`, "env", []string{"prod"})
	if !quoted["prod"] {
		t.Fatalf("quoted label's selected value was lost: %v", quoted)
	}
}

func TestBuilderRestoresSingleQuotedMatchersAndMetric(t *testing.T) {
	expr := `rate({__name__suffix="ignored",__name__='http_requests_total',env='prod'}[5m])`
	selector, err := findBuilderSelector(expr)
	if err != nil || selector.metric != "http_requests_total" {
		t.Fatalf("single-quoted metric not found: %+v, %v", selector, err)
	}
	if selected := builderSelectedValues(expr, "env", []string{"prod", "stage"}); !selected["prod"] || selected["stage"] {
		t.Fatalf("single-quoted selection lost: %v", selected)
	}
	updated, err := addBuilderMatcher(expr, "http_requests_total", "env", "stage")
	if err != nil || strings.Count(updated, "env=") != 1 || !strings.Contains(updated, `env="stage"`) {
		t.Fatalf("single-quoted matcher was not replaced: %q, %v", updated, err)
	}
}

func TestBuilderFindsMatcherAfterComment(t *testing.T) {
	expr := "http_requests_total{job=\"api\", # source, }\n env=\"prod\"}"
	updated, err := addBuilderMatcher(expr, "http_requests_total", "env", "stage")
	if err != nil || strings.Count(updated, "env=") != 1 || !strings.Contains(updated, `env="stage"`) || !strings.Contains(updated, "# source, }\n") {
		t.Fatalf("comment hid existing matcher: %q, %v", updated, err)
	}
}

func TestBuilderRemovalPreservesCommentBoundary(t *testing.T) {
	expr := "http_requests_total{job=\"api\", # source\n env=\"prod\"}"
	updated, err := removeBuilderMatcher(expr, "http_requests_total", "job")
	if err != nil || !strings.Contains(updated, "# source\n") || !strings.Contains(updated, `env="prod"`) {
		t.Fatalf("comment swallowed remaining matcher: %q, %v", updated, err)
	}
}

func TestBuilderOperatorBeforeBraceOnlySelector(t *testing.T) {
	expr := `vector(1) or {__name__="http_requests_total",job="api"}`
	selector, err := findBuilderSelector(expr)
	if err != nil || selector.metric != "http_requests_total" {
		t.Fatalf("operator mistaken for metric: %+v, %v", selector, err)
	}
}

func TestBuilderTrailingCommentKeepsValidComma(t *testing.T) {
	expr := "http_requests_total{job=\"api\", # source, contains comma\n}"
	updated, err := addBuilderMatcher(expr, "http_requests_total", "env", "prod")
	if err != nil || strings.Contains(updated, ",,") || !strings.Contains(updated, "# source, contains comma\nenv=\"prod\"") {
		t.Fatalf("trailing comment caused invalid matcher separator: %q, %v", updated, err)
	}
}

func TestBuilderCommentCommaIsNotMatcherSeparator(t *testing.T) {
	expr := "http_requests_total{job=\"api\" # note, only in comment\n}"
	updated, err := addBuilderMatcher(expr, "http_requests_total", "env", "prod")
	if err != nil || !strings.Contains(updated, "# note, only in comment\n,env=\"prod\"") {
		t.Fatalf("comment comma suppressed matcher separator: %q, %v", updated, err)
	}
}

func TestBuilderMetricNameWithInlineComment(t *testing.T) {
	for _, expr := range []string{
		"{__name__='http_requests_total' # metric\n,job=\"api\"}",
		"{\"http_requests_total\" # metric\n,job=\"api\"}",
	} {
		selector, err := findBuilderSelector(expr)
		if err != nil || selector.metric != "http_requests_total" {
			t.Fatalf("inline comment hid metric name: %+v, %v", selector, err)
		}
	}
}

func TestBuilderQuotedMetricAfterLeadingCommentAndCRLF(t *testing.T) {
	for _, expr := range []string{
		"# heading\n{\"http_requests_total\",job=\"api\"}",
		"# heading\r\n{\"http_requests_total\",job=\"api\"}",
	} {
		selector, err := findBuilderSelector(expr)
		if err != nil || selector.metric != "http_requests_total" {
			t.Fatalf("comment hid metric name: %+v, %v", selector, err)
		}
	}
}

func TestBuilderCommentOnlySelectorDoesNotAddLeadingComma(t *testing.T) {
	expr := "http_requests_total{# heading\n}"
	updated, err := addBuilderMatcher(expr, "http_requests_total", "env", "prod")
	if err != nil || strings.Contains(updated, "\n,") || !strings.Contains(updated, "\nenv=\"prod\"") {
		t.Fatalf("comment-only selector got invalid separator: %q, %v", updated, err)
	}
}

func TestBuilderRestoresValueWithInlineComment(t *testing.T) {
	expr := "http_requests_total{env=\"prod\" # environment\n}"
	selected := builderSelectedValues(expr, "env", []string{"prod", "stage"})
	if !selected["prod"] || selected["stage"] {
		t.Fatalf("inline comment hid selected value: %v", selected)
	}
}

func TestBuilderQuotesReservedMetricNames(t *testing.T) {
	for _, name := range []string{"Inf", "NaN", "and", "or", "bool", "offset", "atan2"} {
		if got := builderMetricExpr(name); got != `{`+`"`+name+`"`+`}` {
			t.Errorf("reserved name %q emitted as %q", name, got)
		}
	}
	if selector, err := findBuilderSelector(`http_requests_total atan2 vector(1)`); err != nil || selector.metric != "http_requests_total" {
		t.Fatalf("atan2 operator mistaken for metric: %+v, %v", selector, err)
	}
}

func TestBuilderIgnoresScalarAndBareGroupModifier(t *testing.T) {
	for _, expr := range []string{
		`http_requests_total + Inf`,
		`http_requests_total + NaN`,
		`http_requests_total * on(job) group_left vector(1)`,
	} {
		selector, err := findBuilderSelector(expr)
		if err != nil || selector.metric != "http_requests_total" {
			t.Errorf("could not identify metric in %q: %+v, %v", expr, selector, err)
		}
	}
}

func TestBuilderHighlightAndRestoredSelection(t *testing.T) {
	for _, test := range []struct {
		name, expr string
		explicit   bool
		index      int
		want       string
	}{
		{"run unchanged", `http_requests_total{env="prod"}`, false, 1, `http_requests_total{env="prod"}`},
		{"run changed", `http_requests_total{env="prod"}`, false, 2, `http_requests_total{env="stage"}`},
		{"enter first value", `http_requests_total{env="stage"}`, true, 1, `http_requests_total{env="prod"}`},
		{"enter checked", `http_requests_total{env=~"^(prod|stage)$"}`, true, 1, `http_requests_total{env=~"^(prod|stage)$"}`},
		{"enter new highlight", `http_requests_total{env=~"^(prod|stage)$"}`, true, 3, `http_requests_total{env="dev"}`},
		{"enter any replaces matcher", `http_requests_total{env="prod"}`, true, 0, `http_requests_total{env!=""}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now()
			m := NewPromqlModel(config.Profile{}, test.expr, now.Add(-time.Hour), now, "auto", "metrics", false)
			m.builderMetric, m.builderDraft, m.builderCol = "http_requests_total", test.expr, 2
			m.builderLabelsFiltered, m.builderValues, m.builderValuesFiltered = []string{"env"}, []string{"(any)", "prod", "stage", "dev"}, []string{"(any)", "prod", "stage", "dev"}
			m.builderValuesLabel, m.builderInitialValue, m.builderValuesIdx = "env", "prod", test.index
			m.builderSelectedValues = builderSelectedValues(test.expr, "env", m.builderValues[1:])
			if err := m.addSelectedBuilderFilter(test.explicit); err != nil || m.builderDraft != test.want {
				t.Fatalf("got %q, want %q, error %v", m.builderDraft, test.want, err)
			}
		})
	}
}

func TestBuilderFailedLookupKeepsExistingMatcher(t *testing.T) {
	now := time.Now()
	expr := `http_requests_total{env="prod"}`
	m := NewPromqlModel(config.Profile{}, expr, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.overlay, m.builderCol, m.builderMetric, m.builderDraft = overlayBuilder, 2, "http_requests_total", expr
	m.builderMetricsFiltered, m.builderLabelsFiltered = []string{"http_requests_total"}, []string{"env"}
	updated, _ := m.Update(builderValuesMsg{id: m.builderValuesID, metric: "http_requests_total", label: "env", errMsg: "lookup failed"})
	m = updated.(PromqlModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(PromqlModel)
	if m.builderDraft != expr {
		t.Fatalf("failed lookup broadened existing matcher: %q", m.builderDraft)
	}
}

func TestBuilderRunUsesHighlightedMetric(t *testing.T) {
	now := time.Now()
	m := NewPromqlModel(config.Profile{}, `http_requests_total`, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.overlay, m.builderCol, m.builderMetric, m.builderDraft = overlayBuilder, 0, "http_requests_total", `http_requests_total`
	m.builderMetricsFiltered, m.builderMetricsIdx = []string{"http_requests_total", "up"}, 1
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m = updated.(PromqlModel)
	if m.query.Value() != "up" {
		t.Fatalf("Ctrl+R ignored highlighted metric: %q", m.query.Value())
	}
}

func TestBuilderRestoreKeepsHighlightedValueAfterSearch(t *testing.T) {
	m := PromqlModel{
		builderCol: 2, builderValuesLabel: "env",
		builderLabelsFiltered: []string{"env"},
		builderValues:         []string{"(any)", "dev", "prod", "stage"},
		builderValuesFiltered: []string{"(any)", "stage"},
		builderValuesIdx:      1,
	}
	m.restoreCachedBuilderValues()
	if got := m.builderCurrentValue(); got != "stage" {
		t.Fatalf("navigation changed highlighted value to %q", got)
	}
}

func TestBuilderIgnoresOlderValueResponse(t *testing.T) {
	m := PromqlModel{
		overlay: overlayBuilder, builderCol: 2, builderValuesID: 4,
		builderMetricsFiltered: []string{"http_requests_total"},
		builderLabelsFiltered:  []string{"env"},
		builderValuesLabel:     "env",
		builderValues:          []string{"(any)", "prod"},
		builderValuesFiltered:  []string{"(any)", "prod"},
		builderSelectedValues:  map[string]bool{"prod": true},
	}
	updated, _ := m.Update(builderValuesMsg{id: 3, metric: "http_requests_total", label: "env", items: []string{"stale"}})
	m = updated.(PromqlModel)
	if len(m.builderValues) != 2 || m.builderValues[1] != "prod" || !m.builderSelectedValues["prod"] {
		t.Fatalf("old response replaced active selection: %v, %v", m.builderValues, m.builderSelectedValues)
	}
}

func TestBuilderCanChangeLabelAndStartNewQueryAfterRun(t *testing.T) {
	now := time.Now()
	original := `http_requests_total{service="payment",namespace="shop"}`
	m := NewPromqlModel(config.Profile{}, original, now.Add(-time.Hour), now, "auto", "metrics", false)
	m.cacheDataset = "metrics"
	m.cacheMetrics = []string{"http_requests_total", "http_server_duration_count"}
	m.cacheLabels = map[string][]string{"http_requests_total": {"namespace", "service", "status"}}
	m.cacheValues = map[string]map[string][]string{"http_requests_total": {"status": {"200"}}}
	press := func(key tea.KeyType) {
		t.Helper()
		updated, _ := m.Update(tea.KeyMsg{Type: key})
		m = updated.(PromqlModel)
	}
	press(tea.KeyCtrlB)
	press(tea.KeyEnter)
	if m.builderCurrentLabel() != "namespace" {
		t.Fatalf("expected namespace label, got %q", m.builderCurrentLabel())
	}
	press(tea.KeyCtrlX)
	if want := `http_requests_total{service="payment"}`; m.query.Value() != want {
		t.Fatalf("remove label changed wrong part of query: %q", m.query.Value())
	}
	m.builderLabelsIdx = 3 // status
	press(tea.KeyEnter)
	press(tea.KeyEnter)
	press(tea.KeyCtrlR)
	if want := `http_requests_total{service="payment",status="200"}`; m.query.Value() != want {
		t.Fatalf("changing label after query run failed: %q", m.query.Value())
	}
	press(tea.KeyCtrlB)
	press(tea.KeyEnter)
	previous := m.query.Value()
	press(tea.KeyCtrlN)
	if m.builderDraft != "" || m.query.Value() != "" || m.builderCol != 0 || len(m.builderMetricsFiltered) != 2 {
		t.Fatalf("new query did not show metric picker: draft %q, query %q, col %d, metrics %v", m.builderDraft, m.query.Value(), m.builderCol, m.builderMetricsFiltered)
	}
	press(tea.KeyEsc)
	if m.query.Value() != previous {
		t.Fatalf("cancel new query should restore previous: %q", m.query.Value())
	}
	press(tea.KeyEnter)
	press(tea.KeyCtrlN)
	m.builderMetricsIdx = 1
	press(tea.KeyEnter)
	press(tea.KeyCtrlR)
	if want := `http_server_duration_count`; m.query.Value() != want {
		t.Fatalf("new metric query failed: got %q want %q", m.query.Value(), want)
	}
}

func TestExtractChartDataGroupsSeriesByMetricLabelSet(t *testing.T) {
	m := PromqlModel{
		dataRows: []table.Row{
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T02:00:00+05:30",
				promqlMetricKey:        `cpu_usage{container_id="aaa", host.arch="amd64"}`,
				promqlValueKey:         "1",
			}),
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T04:00:00+05:30",
				promqlMetricKey:        `cpu_usage{container_id="aaa", host.arch="amd64"}`,
				promqlValueKey:         "2",
			}),
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T02:00:00+05:30",
				promqlMetricKey:        `cpu_usage{container_id="bbb", host.arch="arm64"}`,
				promqlValueKey:         "100",
			}),
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T04:00:00+05:30",
				promqlMetricKey:        `cpu_usage{container_id="bbb", host.arch="arm64"}`,
				promqlValueKey:         "200",
			}),
		},
	}

	series := m.extractChartData()
	if len(series) != 2 {
		t.Fatalf("series count = %d, want 2", len(series))
	}
	if !reflect.DeepEqual(series[0].values, []float64{1, 2}) {
		t.Fatalf("series[0] values = %#v, want %#v", series[0].values, []float64{1, 2})
	}
	if !reflect.DeepEqual(series[1].values, []float64{100, 200}) {
		t.Fatalf("series[1] values = %#v, want %#v", series[1].values, []float64{100, 200})
	}
	if series[0].label == series[1].label {
		t.Fatalf("series labels should be distinct, got %q", series[0].label)
	}
}

func TestChartSeriesPointsPreservesRawSeries(t *testing.T) {
	m := PromqlModel{
		dataRows: []table.Row{
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T04:00:00+05:30",
				promqlMetricKey:        `cpu_usage{host.arch="amd64"}`,
				promqlValueKey:         "2",
			}),
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T02:00:00+05:30",
				promqlMetricKey:        `cpu_usage{host.arch="amd64"}`,
				promqlValueKey:         "1",
			}),
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T02:00:00+05:30",
				promqlMetricKey:        `cpu_usage{host.arch="arm64"}`,
				promqlValueKey:         "100",
			}),
			table.NewRow(table.RowData{
				promqlTimestampFullKey: "2026-01-02T04:00:00+05:30",
				promqlMetricKey:        `cpu_usage{host.arch="arm64"}`,
				promqlValueKey:         "200",
			}),
		},
	}

	got := m.chartSeriesPoints()
	if len(got) != 2 {
		t.Fatalf("series count = %d, want 2", len(got))
	}
	if got[0].points[0].Value != 100 || got[0].points[1].Value != 200 {
		t.Fatalf("first series values = %#v, want highest latest-value series 100,200", got[0].points)
	}
	if got[1].points[0].Value != 1 || got[1].points[1].Value != 2 {
		t.Fatalf("second series values = %#v, want lower latest-value series 1,2", got[1].points)
	}
	if !got[0].points[0].Time.Before(got[0].points[1].Time) {
		t.Fatalf("first series timestamps not sorted: %#v", got[0].points)
	}
	if got[0].color == got[1].color {
		t.Fatalf("series colors should be unique, got %q", got[0].color)
	}
}

func TestChartSeriesColorDoesNotRepeatForManySeries(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 40; i++ {
		color := string(chartSeriesColor(i))
		if seen[color] {
			t.Fatalf("chartSeriesColor(%d) repeated color %s", i, color)
		}
		seen[color] = true
	}
}

func TestFormatCompactChartValue(t *testing.T) {
	tests := []struct {
		value float64
		want  string
	}{
		{value: 8, want: "8"},
		{value: 8.5, want: "8.5"},
		{value: 580000, want: "580k"},
		{value: 580500, want: "580.5k"},
		{value: 1722407, want: "1.7M"},
		{value: -1250, want: "-1.2k"},
	}

	for _, tt := range tests {
		if got := formatCompactChartValue(tt.value); got != tt.want {
			t.Fatalf("formatCompactChartValue(%v) = %q, want %q", tt.value, got, tt.want)
		}
	}
}

func TestFormatChartTime12h(t *testing.T) {
	tests := []struct {
		value time.Time
		want  string
	}{
		{value: time.Date(2026, 1, 2, 14, 10, 0, 0, time.UTC), want: "2:10pm"},
		{value: time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC), want: "3:00pm"},
		{value: time.Date(2026, 1, 2, 9, 30, 0, 0, time.UTC), want: "9:30am"},
	}

	for _, tt := range tests {
		if got := formatChartTime12h(tt.value); got != tt.want {
			t.Fatalf("formatChartTime12h(%v) = %q, want %q", tt.value, got, tt.want)
		}
	}
}

func TestChartTimeRangeTitleUsesDisplayMode(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("IST", 5*60*60+30*60)
	defer func() { time.Local = oldLocal }()

	firstUTC := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	lastUTC := time.Date(2026, 1, 2, 9, 10, 0, 0, time.UTC)
	rows := []table.Row{
		table.NewRow(table.RowData{
			promqlTimestampFullKey: firstUTC.Format(time.RFC3339),
			promqlMetricKey:        `cpu_usage{host.arch="amd64"}`,
			promqlValueKey:         "1",
		}),
		table.NewRow(table.RowData{
			promqlTimestampFullKey: lastUTC.Format(time.RFC3339),
			promqlMetricKey:        `cpu_usage{host.arch="amd64"}`,
			promqlValueKey:         "2",
		}),
	}

	localModel := PromqlModel{dataRows: rows}
	localModel.timeRange.SetDisplayMode(TimeDisplayLocal)
	if got, want := localModel.chartTimeRangeTitle(), "📊 2:30pm → 2:40pm"; got != want {
		t.Fatalf("local title = %q, want %q", got, want)
	}

	utcModel := PromqlModel{dataRows: rows}
	utcModel.timeRange.SetDisplayMode(TimeDisplayUTC)
	if got, want := utcModel.chartTimeRangeTitle(), "📊 9:00am → 9:10am"; got != want {
		t.Fatalf("utc title = %q, want %q", got, want)
	}
}

func TestPromqlModeToggleUsesCtrlSpace(t *testing.T) {
	if !isPromqlModeToggleKey(tea.KeyMsg{Type: tea.KeyCtrlAt}) {
		t.Fatal("ctrl+space should toggle PromQL mode")
	}
	if isPromqlModeToggleKey(tea.KeyMsg{Type: tea.KeySpace}) {
		t.Fatal("plain space should not toggle PromQL mode")
	}
}

func TestPromqlInstantToBothPreservesEndTime(t *testing.T) {
	start := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	m := NewPromqlModel(config.Profile{}, "", start, end, "1m", "metrics", true)
	m.mode = promqlModeInstant
	m.focused = 3 // step panel

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlAt})
	got := next.(PromqlModel)
	if got.mode != promqlModeBoth {
		t.Fatalf("mode = %q, want %q", got.mode, promqlModeBoth)
	}
	if !got.timeRange.end.Time().Equal(end) {
		t.Fatalf("end time changed to %s, want %s", got.timeRange.end.Time(), end)
	}
	if wantStart := end.Add(OneHour); !got.timeRange.start.Time().Equal(wantStart) {
		t.Fatalf("start time = %s, want %s", got.timeRange.start.Time(), wantStart)
	}
}

func TestNormalizePromqlRangeWindowFixesInvalidRange(t *testing.T) {
	end := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	start := end.Add(time.Hour)

	gotStart, gotEnd := normalizePromqlRangeWindow(start.Format(time.RFC3339), end.Format(time.RFC3339))
	if gotEnd != end.Format(time.RFC3339) {
		t.Fatalf("end = %q, want %q", gotEnd, end.Format(time.RFC3339))
	}
	if gotStart != end.Add(OneHour).Format(time.RFC3339) {
		t.Fatalf("start = %q, want %q", gotStart, end.Add(OneHour).Format(time.RFC3339))
	}
}

func TestPromqlBothModeRendersChartRowsWhenInstantRowsEmpty(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	end := start.Add(10 * time.Minute)
	m := NewPromqlModel(config.Profile{}, "cpu_usage", start, end, "1m", "metrics", false)
	m.width = 100
	m.height = 40
	m.hasQueried = true
	m.mode = promqlModeBoth
	m.chartMode = true
	m.dataRows = nil
	m.chartRows = []table.Row{
		table.NewRow(table.RowData{
			promqlTimestampFullKey: start.Format(time.RFC3339),
			promqlMetricKey:        `cpu_usage{host="a"}`,
			promqlValueKey:         "1",
		}),
		table.NewRow(table.RowData{
			promqlTimestampFullKey: end.Format(time.RFC3339),
			promqlMetricKey:        `cpu_usage{host="a"}`,
			promqlValueKey:         "2",
		}),
	}

	view := m.View()
	if strings.Contains(view, "no results for this query") {
		t.Fatalf("both mode should render chart rows when instant rows are empty:\n%s", view)
	}
	if !strings.Contains(view, "RESULTS | Chart View") {
		t.Fatalf("expected chart view, got:\n%s", view)
	}
}

func TestPromqlBothModeKeepsInstantRowsForTable(t *testing.T) {
	m := PromqlModel{mode: promqlModeBoth}
	instantRows := []table.Row{
		table.NewRow(table.RowData{
			promqlTimestampFullKey: "2026-01-02T09:00:00Z",
			promqlMetricKey:        `cpu_usage{host="instant"}`,
			promqlValueKey:         "9",
		}),
	}
	rangeRows := []table.Row{
		table.NewRow(table.RowData{
			promqlTimestampFullKey: "2026-01-02T08:55:00Z",
			promqlMetricKey:        `cpu_usage{host="range"}`,
			promqlValueKey:         "1",
		}),
		table.NewRow(table.RowData{
			promqlTimestampFullKey: "2026-01-02T09:00:00Z",
			promqlMetricKey:        `cpu_usage{host="range"}`,
			promqlValueKey:         "2",
		}),
	}
	msg := PromqlFetchData{
		status:      fetchOk,
		resultType:  "vector",
		chartResult: "matrix",
		rows:        instantRows,
		chartRows:   rangeRows,
	}

	next, _ := m.Update(msg)
	got := next.(PromqlModel)
	if !got.chartMode {
		t.Fatal("both mode should default to chart view")
	}
	if !reflect.DeepEqual(got.dataRows, instantRows) {
		t.Fatalf("table rows = %#v, want instant rows %#v", got.dataRows, instantRows)
	}
	if !reflect.DeepEqual(got.chartRows, rangeRows) {
		t.Fatalf("chart rows = %#v, want range rows %#v", got.chartRows, rangeRows)
	}
}

func TestPromqlModelFormatTSUsesLocalTime(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("IST", 5*60*60+30*60)
	defer func() { time.Local = oldLocal }()

	utc := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	got := promqlModelFormatTS(float64(utc.Unix()), TimeDisplayLocal)
	want := "2026-01-02T15:30:00+05:30"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPromqlModelFormatTSUsesUTC(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("IST", 5*60*60+30*60)
	defer func() { time.Local = oldLocal }()

	utc := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	got := promqlModelFormatTS(float64(utc.Unix()), TimeDisplayUTC)
	want := "2026-01-02T10:00:00Z"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolvePromqlStep(t *testing.T) {
	start := time.Date(2026, 5, 29, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		step     string
		duration time.Duration
		want     string
	}{
		{name: "manual unchanged", step: "5m", duration: time.Hour, want: "5m"},
		{name: "ten minute range", step: "auto", duration: 10 * time.Minute, want: "15s"},
		{name: "one hour range", step: "auto", duration: time.Hour, want: "1m"},
		{name: "one day range", step: "auto", duration: 24 * time.Hour, want: "15m"},
		{name: "empty uses auto", step: "", duration: 6 * time.Hour, want: "5m"},
		{name: "invalid uses auto", step: "now", duration: time.Hour, want: "1m"},
		{name: "compound manual unchanged", step: "1h30m", duration: 24 * time.Hour, want: "1h30m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolvePromqlStep(tt.step, start, start.Add(tt.duration))
			if got != tt.want {
				t.Fatalf("ResolvePromqlStep(%q, %s) = %q, want %q", tt.step, tt.duration, got, tt.want)
			}
		})
	}
}
