package metrics_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
)

// The alert rules live in observability/prometheus (promtool tests them: `make alerts-test`).
// These checks keep them in step with the Go side and with their own tests and runbooks.

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("../../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func alertNames(rules string) []string {
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^\s*- alert: (\w+)`).FindAllStringSubmatch(rules, -1) {
		names = append(names, m[1])
	}
	return names
}

// Every alert has a promtool test and a runbook section in the plan.
func TestEveryAlertHasTestAndRunbook(t *testing.T) {
	rules := readRepoFile(t, "observability/prometheus/alerts.yml")
	tests := readRepoFile(t, "observability/prometheus/alerts_test.yml")
	plan := strings.ToLower(readRepoFile(t, "plans/10b-observability.md"))
	names := alertNames(rules)
	if len(names) == 0 {
		t.Fatal("no alerts found")
	}
	for _, n := range names {
		if !regexp.MustCompile(`alertname: ` + n + `\b`).MatchString(tests) {
			t.Errorf("alert %s has no test in alerts_test.yml", n)
		}
		if !strings.Contains(plan, "#### "+strings.ToLower(n)) {
			t.Errorf("alert %s has no runbook section (#### %s) in plans/10b-observability.md", n, n)
		}
		if !strings.Contains(rules, "runbook: plans/10b-observability.md#"+strings.ToLower(n)) {
			t.Errorf("alert %s has no runbook annotation", n)
		}
	}
}

// Every reconcile_problems kind an alert names is one the server sets.
func TestAlertProblemKindsExist(t *testing.T) {
	rules := readRepoFile(t, "observability/prometheus/alerts.yml")
	for _, m := range regexp.MustCompile(`reconcile_problems\{kind=~?"([^"]+)"\}`).FindAllStringSubmatch(rules, -1) {
		for _, kind := range strings.Split(m[1], "|") {
			if !slices.Contains(metrics.ProblemKinds, kind) {
				t.Errorf("alerts.yml names reconcile_problems kind %q, which the server never sets", kind)
			}
		}
	}
}
