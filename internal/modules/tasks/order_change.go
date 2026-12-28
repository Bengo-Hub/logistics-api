package tasks

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"
	"github.com/google/uuid"

	"github.com/bengobox/logistics-service/internal/ent"
	"github.com/bengobox/logistics-service/internal/ent/task"
	"github.com/bengobox/logistics-service/internal/ent/taskassignment"
)

// Metadata keys that say which version of the order a task shows.
const (
	metaOrderRevision = "order_revision"
	metaOrderAsOf     = "order_as_of"
)

// OrderChange is an order as ordering has it after its items changed or its balance was paid.
type OrderChange struct {
	Items          []map[string]any
	CashOnDelivery float64 // what the rider collects now, 0 when nothing is owed
	PaymentMethod  string
	Currency       string
	Revision       int // number of item changes on the order
	AsOf           time.Time
}

// setCollect records what the rider collects in the task's metadata.
func setCollect(metadata map[string]any, cash float64, paymentMethod string) {
	if cash > 0 {
		metadata["cash_on_delivery"] = cash
		metadata["payment_method"] = "cod"
	} else if paymentMethod != "" {
		metadata["payment_method"] = paymentMethod
	}
}

// olderThan reports whether the task already shows this version of the order or a later one.
func (c OrderChange) olderThan(t *ent.Task) bool {
	seen := int(metadataNumber(t.Metadata[metaOrderRevision]))
	if c.Revision != seen {
		return c.Revision < seen
	}
	at, err := time.Parse(time.RFC3339Nano, metadataString(t.Metadata, metaOrderAsOf))
	return err == nil && !c.AsOf.After(at)
}

// patch returns the task metadata after the change.
func (c OrderChange) patch(t *ent.Task) map[string]any {
	add := map[string]any{
		"cash_on_delivery": float64(0), // also in metadata: taskCODAmount falls back to it
		metaOrderRevision:  c.Revision,
		metaOrderAsOf:      c.AsOf.UTC().Format(time.RFC3339Nano),
	}
	setCollect(add, c.CashOnDelivery, c.PaymentMethod)
	if desc, count := describeItems(c.Items); count > 0 {
		add["items_description"], add["item_count"] = desc, count
	}
	return mergeMeta(t.Metadata, add)
}

// riderText tells the rider what is different for them, or "" when nothing is.
func (c OrderChange) riderText(t *ent.Task) string {
	parts := make([]string, 0, 2)
	if desc, count := describeItems(c.Items); count > 0 && desc != metadataString(t.Metadata, "items_description") {
		parts = append(parts, "Items are now "+desc+".")
	}
	if money.Round2(c.CashOnDelivery) != money.Round2(taskCODAmount(t)) {
		if c.CashOnDelivery > 0 {
			parts = append(parts, strings.TrimSpace(fmt.Sprintf("Collect %s %.2f from the customer.", c.Currency, c.CashOnDelivery)))
		} else {
			parts = append(parts, "The customer has paid, so there is nothing to collect.")
		}
	}
	return strings.Join(parts, " ")
}

// ApplyOrderChange brings an open task up to date with its order: the item list the rider checks
// at the counter and the amount they collect. An older version of the order is ignored, so events
// may repeat or arrive out of order.
func (s *Service) ApplyOrderChange(ctx context.Context, t *ent.Task, c OrderChange) error {
	if IsTerminal(t.Status) || c.olderThan(t) {
		return nil
	}
	n, err := s.client.Task.Update().
		Where(task.ID(t.ID), task.TenantID(t.TenantID), task.StatusEQ(t.Status), task.UpdatedAtEQ(t.UpdatedAt)).
		SetCashOnDelivery(c.CashOnDelivery).
		SetMetadata(c.patch(t)).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("tasks: apply order change: %w", err)
	}
	if n == 0 {
		return ErrTaskChanged
	}
	text := c.riderText(t)
	if text == "" {
		return nil
	}
	s.recordEvent(ctx, t.ID, "order_changed", Actor{Type: "ordering"}, map[string]any{"change": text})
	s.notifyRider(ctx, t.TenantID, s.activeRider(ctx, t.ID), t.ID, "job_changed", "Order "+orderLabel(t)+" changed", text)
	return nil
}

// activeRider returns the fleet member holding the task, or uuid.Nil.
func (s *Service) activeRider(ctx context.Context, taskID uuid.UUID) uuid.UUID {
	a, err := s.client.TaskAssignment.Query().
		Where(taskassignment.TaskID(taskID), taskassignment.StatusIn(activeAssignmentStatuses...)).
		First(ctx)
	if err != nil {
		return uuid.Nil
	}
	return a.FleetMemberID
}
