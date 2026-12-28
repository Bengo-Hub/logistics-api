package consumers

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

func itemsChangedEvent(tenant, order uuid.UUID, fulfilment, cash string) []byte {
	return []byte(fmt.Sprintf(`{"tenant_id":%q,"payload":{"order_id":%q,"fulfillment_type":%q,
		"items":[{"name":"Pizza","quantity":2}],"items_revision":2,%s"payment_method":"mpesa",
		"currency":"KES","as_of":"2026-12-27T09:00:00.5Z"}}`, tenant, order, fulfilment, cash))
}

func TestParseChangedOrder(t *testing.T) {
	tenant, order := uuid.New(), uuid.New()
	got, err := parseChangedOrder(itemsChangedEvent(tenant, order, "delivery", `"cash_on_delivery":300,`))
	if err != nil {
		t.Fatal(err)
	}
	if got.tenantID != tenant || got.ref != "order:"+order.String() || !got.delivery {
		t.Errorf("order = %+v; tasks are keyed order:<uuid>", got)
	}
	c := got.change
	if c.CashOnDelivery != 300 || c.Revision != 2 || c.PaymentMethod != "mpesa" || c.Currency != "KES" || len(c.Items) != 1 {
		t.Errorf("change = %+v", c)
	}
	if !c.AsOf.Equal(time.Date(2026, 12, 27, 9, 0, 0, 500_000_000, time.UTC)) {
		t.Errorf("as of %v", c.AsOf)
	}
}

func TestParseChangedOrderKnowsWhoNeedsARider(t *testing.T) {
	for fulfilment, delivery := range map[string]bool{"delivery": true, "scheduled": true, "": true, "pickup": false, "dine_in": false} {
		got, err := parseChangedOrder(itemsChangedEvent(uuid.New(), uuid.New(), fulfilment, `"cash_on_delivery":0,`))
		if err != nil {
			t.Fatal(err)
		}
		if got.delivery != delivery {
			t.Errorf("%q: delivery = %v, want %v", fulfilment, got.delivery, delivery)
		}
	}
}

func TestParseChangedOrderRefusesUnusableEvents(t *testing.T) {
	bad := map[string][]byte{
		"not json":          []byte("{"),
		"no tenant":         itemsChangedEvent(uuid.Nil, uuid.New(), "delivery", `"cash_on_delivery":0,`),
		"no order":          itemsChangedEvent(uuid.New(), uuid.Nil, "delivery", `"cash_on_delivery":0,`),
		"amount is missing": itemsChangedEvent(uuid.New(), uuid.New(), "delivery", ""),
	}
	for name, data := range bad {
		if _, err := parseChangedOrder(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
