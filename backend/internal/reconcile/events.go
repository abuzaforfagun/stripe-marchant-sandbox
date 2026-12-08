package reconcile

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/lib/pq"
	"github.com/stripe/stripe-go/v87"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// Step 3: replay events we never stored.
//
// Stripe keeps every event for 30 days, delivered or not. We list every type the webhook
// handles, drop the ones already in stripe_events, and process the rest with the webhook's own
// Process, oldest first. If the same event is delivered by webhook at the same moment, the
// stripe_events primary key makes one of them a duplicate, so nothing runs twice. Order does not
// matter: Sync always applies Stripe's current state, so an old event changes nothing.
func (s *Service) replayEvents(ctx context.Context, r *Report) error {
	since := time.Now().Add(-s.cfg.EventLookback)
	events, err := s.deps.Gateway.ListEvents(ctx, since, webhooks.HandledTypes())
	if err != nil {
		return err
	}
	missing, err := s.notStored(ctx, events)
	if err != nil {
		return err
	}
	slices.SortStableFunc(missing, func(a, b stripe.Event) int { return cmp.Compare(a.Created, b.Created) })

	for _, ev := range missing {
		if ev.Livemode {
			// Our keys are test-mode only, so a live event means something is badly wrong.
			r.Waiting.LivemodeEvents = append(r.Waiting.LivemodeEvents, ev.ID)
			continue
		}
		res, err := s.deps.Events.Process(ctx, ev)
		if err != nil {
			s.itemFailed(ctx, r, "event", ev.ID, err)
			continue
		}
		if res.Duplicate {
			continue // a webhook delivered it meanwhile
		}
		r.Did.EventsReplayed[res.Status]++
		if res.Status == webhooks.StatusFlagged {
			r.addFlag(Flag{Kind: "event", ID: ev.ID, Detail: res.Detail})
		}
	}
	return nil
}

// notStored returns the events whose ids are not in stripe_events.
func (s *Service) notStored(ctx context.Context, events []stripe.Event) ([]stripe.Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	ids := make([]string, len(events))
	for i, ev := range events {
		ids[i] = ev.ID
	}
	stored, err := s.ids(ctx, `SELECT id FROM stripe_events WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	isStored := map[string]bool{}
	for _, id := range stored {
		isStored[id] = true
	}
	var missing []stripe.Event
	for _, ev := range events {
		if !isStored[ev.ID] {
			missing = append(missing, ev)
		}
	}
	return missing, nil
}
