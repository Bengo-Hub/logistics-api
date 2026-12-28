package tasks

import (
	"testing"
	"time"

	"github.com/bengobox/logistics-service/internal/ent"
)

var changedAt = time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)

func burgerTask(cash float64) *ent.Task {
	return &ent.Task{CashOnDelivery: cash, Metadata: map[string]any{
		"order_number": "ORD-9", "items_description": "2x Burger", "item_count": 2.0,
		"cash_on_delivery": cash, "pod_code": "482913",
	}}
}

func TestOrderChangeSetsWhatTheRiderCollects(t *testing.T) {
	task := burgerTask(0)
	c := OrderChange{
		Items:          []map[string]any{{"name": "Burger", "quantity": 1.0}, {"name": "Pizza", "quantity": 1.0}},
		CashOnDelivery: 300, Currency: "KES", Revision: 1, AsOf: changedAt,
	}
	want := "Items are now 1x Burger, 1x Pizza. Collect KES 300.00 from the customer."
	if got := c.riderText(task); got != want {
		t.Errorf("rider text = %q, want %q", got, want)
	}
	meta := c.patch(task)
	if meta["items_description"] != "1x Burger, 1x Pizza" || meta["item_count"] != 2 || meta["payment_method"] != "cod" {
		t.Errorf("metadata = %v", meta)
	}
	if meta["pod_code"] != "482913" {
		t.Error("the change dropped the delivery code")
	}
	if got := taskCODAmount(&ent.Task{CashOnDelivery: 300, Metadata: meta}); got != 300 {
		t.Errorf("collects %v, want 300", got)
	}
}

func TestOrderChangeClearsAPaidBalance(t *testing.T) {
	task := burgerTask(300)
	c := OrderChange{Items: []map[string]any{{"name": "Burger", "quantity": 2.0}}, PaymentMethod: "mpesa", Currency: "KES", Revision: 1, AsOf: changedAt}
	if got, want := c.riderText(task), "The customer has paid, so there is nothing to collect."; got != want {
		t.Errorf("rider text = %q, want %q", got, want)
	}
	meta := c.patch(task)
	if got := taskCODAmount(&ent.Task{Metadata: meta}); got != 0 {
		t.Errorf("the rider would still collect %v after the customer paid", got)
	}
	if meta["payment_method"] != "mpesa" {
		t.Errorf("payment method = %v", meta["payment_method"])
	}
}

func TestOrderChangeSaysNothingWhenNothingIsDifferent(t *testing.T) {
	c := OrderChange{Items: []map[string]any{{"name": "Burger", "quantity": 2.0}}, CashOnDelivery: 300, Currency: "KES", Revision: 1, AsOf: changedAt}
	if got := c.riderText(burgerTask(300)); got != "" {
		t.Errorf("rider text = %q", got)
	}
}

func TestOrderChangeIgnoresOlderVersions(t *testing.T) {
	seen := &ent.Task{Metadata: map[string]any{metaOrderRevision: 2.0, metaOrderAsOf: changedAt.Format(time.RFC3339Nano)}}
	cases := []struct {
		name     string
		task     *ent.Task
		revision int
		at       time.Time
		older    bool
	}{
		{"first change of a task", &ent.Task{}, 1, changedAt, false},
		{"earlier change arriving late", seen, 1, changedAt.Add(time.Minute), true},
		{"same event again", seen, 2, changedAt, true},
		{"balance paid after the change", seen, 2, changedAt.Add(time.Second), false},
		{"next change", seen, 3, changedAt.Add(-time.Second), false},
	}
	for _, c := range cases {
		if got := (OrderChange{Revision: c.revision, AsOf: c.at}).olderThan(c.task); got != c.older {
			t.Errorf("%s: older = %v, want %v", c.name, got, c.older)
		}
	}
}
