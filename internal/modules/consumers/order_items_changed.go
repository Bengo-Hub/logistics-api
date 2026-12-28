package consumers

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/modules/tasks"
)

const orderItemsChangedConsumer = "logistics-service-order-items-changed"

// orderChangeRetryDelay is how long a change waits before it is looked at again.
const orderChangeRetryDelay = 10 * time.Second

// OrderItemsChangedConsumer keeps an open delivery task in step with its order when the outlet
// swaps items after the customer called, or when the customer pays the balance of such a change:
// the rider sees what is in the bag and what to collect.
type OrderItemsChangedConsumer struct {
	log     *zap.Logger
	taskSvc *tasks.Service
	svcCtx  context.Context //nolint:containedctx
}

// NewOrderItemsChangedConsumer creates the consumer.
func NewOrderItemsChangedConsumer(log *zap.Logger, taskSvc *tasks.Service) *OrderItemsChangedConsumer {
	return &OrderItemsChangedConsumer{log: log.Named("consumers.order_items_changed"), taskSvc: taskSvc, svcCtx: context.Background()}
}

// Start consumes ordering.order.items_changed until ctx ends.
func (c *OrderItemsChangedConsumer) Start(ctx context.Context, js nats.JetStreamContext) error {
	c.svcCtx = ctx
	eventslib.SubscribeQueueWithRebind(
		c.log, js, "ordering", "ordering.order.items_changed", orderItemsChangedConsumer, c.handleMessage,
		nats.Durable(orderItemsChangedConsumer),
		nats.AckExplicit(),
		nats.AckWait(30*time.Second),
		nats.MaxDeliver(5),
		nats.DeliverNew(),
	)
	c.log.Info("order items changed consumer started", zap.String("durable", orderItemsChangedConsumer))
	<-ctx.Done()
	return nil
}

// changedOrder is an ordering.order.items_changed event as a delivery task needs it.
type changedOrder struct {
	tenantID uuid.UUID
	ref      string
	delivery bool
	change   tasks.OrderChange
}

func parseChangedOrder(data []byte) (*changedOrder, error) {
	var evt struct {
		TenantID uuid.UUID `json:"tenant_id"`
		Payload  struct {
			OrderID         uuid.UUID        `json:"order_id"`
			FulfillmentType string           `json:"fulfillment_type"`
			Items           []map[string]any `json:"items"`
			ItemsRevision   int              `json:"items_revision"`
			CashOnDelivery  *float64         `json:"cash_on_delivery"`
			PaymentMethod   string           `json:"payment_method"`
			Currency        string           `json:"currency"`
			AsOf            time.Time        `json:"as_of"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &evt); err != nil {
		return nil, err
	}
	p := evt.Payload
	if evt.TenantID == uuid.Nil || p.OrderID == uuid.Nil {
		return nil, fmt.Errorf("missing tenant or order")
	}
	if p.CashOnDelivery == nil {
		// Never read a missing amount as "nothing to collect".
		return nil, fmt.Errorf("order %s: no amount to collect", p.OrderID)
	}
	return &changedOrder{
		tenantID: evt.TenantID,
		ref:      "order:" + p.OrderID.String(),
		delivery: p.FulfillmentType != "pickup" && p.FulfillmentType != "dine_in",
		change: tasks.OrderChange{
			Items:          p.Items,
			CashOnDelivery: *p.CashOnDelivery,
			PaymentMethod:  p.PaymentMethod,
			Currency:       p.Currency,
			Revision:       p.ItemsRevision,
			AsOf:           p.AsOf,
		},
	}, nil
}

func (c *OrderItemsChangedConsumer) handleMessage(msg *nats.Msg) {
	order, err := parseChangedOrder(msg.Data)
	if err != nil {
		c.log.Warn("order items changed: unusable event", zap.Error(err))
		_ = msg.Ack()
		return
	}
	if !order.delivery {
		_ = msg.Ack()
		return
	}
	ctx, cancel := context.WithTimeout(c.svcCtx, 20*time.Second)
	defer cancel()
	t, err := c.taskSvc.FindTaskByReference(ctx, order.tenantID, order.ref)
	if err == nil && t == nil {
		// The order is not ready yet, or its ready event is being handled right now with the older
		// items. One more look covers the second case.
		if meta, mErr := msg.Metadata(); mErr == nil && meta.NumDelivered == 1 {
			_ = msg.NakWithDelay(orderChangeRetryDelay)
			return
		}
		_ = msg.Ack()
		return
	}
	if err == nil {
		err = c.taskSvc.ApplyOrderChange(ctx, t, order.change)
	}
	if err != nil {
		c.log.Warn("order items changed: task not updated yet", zap.String("ref", order.ref), zap.Error(err))
		_ = msg.NakWithDelay(orderChangeRetryDelay)
		return
	}
	_ = msg.Ack()
}
