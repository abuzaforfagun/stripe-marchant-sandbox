package webhooks_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// The stripe-cli service in docker-compose.yml forwards only the events it lists. If that list
// and the handled types drift apart, events are lost in development, or replayed by
// reconciliation (plans/09) but never delivered.
func TestHandledTypesMatchComposeEventsList(t *testing.T) {
	compose, err := os.ReadFile("../../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`--events\s+(\S+)`).FindSubmatch(compose)
	if m == nil {
		t.Fatal("no --events list in docker-compose.yml")
	}
	listed := strings.Split(string(m[1]), ",")
	slices.Sort(listed)

	handled := webhooks.HandledTypes()
	if !slices.Equal(listed, handled) {
		t.Fatalf("docker-compose.yml --events\n  %v\ndiffers from webhooks.HandledTypes()\n  %v", listed, handled)
	}
	if len(handled) > 20 {
		t.Fatalf("%d handled types: Stripe's events list accepts at most 20", len(handled))
	}
}
