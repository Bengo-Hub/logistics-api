package consumers

import (
	"context"
	"errors"
	"fmt"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

const (
	employeeUpsertedSubject = "erp.employee.upserted"
	employeeUpsertedDurable = "logistics-service-employee-upserted"
)

// employeeFollower is the fleet service (fleet.Service.FollowEmployee).
type employeeFollower interface {
	FollowEmployee(ctx context.Context, tenantID, authUserID uuid.UUID, left bool) error
}

// EmployeeConsumer takes staff riders off jobs once erp-api says they left the company, and brings
// them back when they are on staff again.
type EmployeeConsumer struct {
	log    *zap.Logger
	riders employeeFollower
	svcCtx context.Context //nolint:containedctx
}

// NewEmployeeConsumer creates the consumer.
func NewEmployeeConsumer(log *zap.Logger, riders employeeFollower) *EmployeeConsumer {
	return &EmployeeConsumer{log: log.Named("consumers.employee"), riders: riders, svcCtx: context.Background()}
}

// Start consumes erp.employee.upserted until ctx ends. It creates the erp stream when erp-api has
// not yet, with the settings the other services use.
func (c *EmployeeConsumer) Start(ctx context.Context, js nats.JetStreamContext) error {
	c.svcCtx = ctx
	if _, err := js.StreamInfo("erp"); err != nil {
		if _, err := js.AddStream(&nats.StreamConfig{
			Name: "erp", Subjects: []string{"erp.>"}, Retention: nats.LimitsPolicy,
			MaxAge: 72 * time.Hour, Storage: nats.FileStorage,
		}); err != nil && !errors.Is(err, nats.ErrStreamNameAlreadyInUse) {
			return fmt.Errorf("employee events: ensure erp stream: %w", err)
		}
	}
	eventslib.SubscribeQueueWithRebind(
		c.log, js, "erp", employeeUpsertedSubject, employeeUpsertedDurable, c.handleMessage,
		nats.Durable(employeeUpsertedDurable),
		nats.AckExplicit(),
		nats.AckWait(30*time.Second),
		nats.MaxDeliver(5),
		nats.DeliverAll(), // the handler is idempotent, so the last days are replayed on first start
	)
	c.log.Info("employee consumer started", zap.String("durable", employeeUpsertedDurable))
	<-ctx.Done()
	return nil
}

// employeeState returns the login of an employee and whether they have left the company (or were
// removed from the staff list). ok is false when the event names no login: such a person cannot ride.
func employeeState(evt *eventslib.Event) (authUserID uuid.UUID, left, ok bool) {
	if evt == nil || evt.TenantID == uuid.Nil {
		return uuid.Nil, false, false
	}
	raw, _ := evt.Payload["auth_user_id"].(string)
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, false, false
	}
	terminated, _ := evt.Payload["terminated"].(bool)
	deleted, _ := evt.Payload["deleted"].(bool)
	return id, terminated || deleted, true
}

func (c *EmployeeConsumer) handleMessage(msg *nats.Msg) {
	evt, err := eventslib.FromJSON(msg.Data)
	if err != nil {
		c.log.Warn("employee upserted: bad envelope", zap.Error(err))
		_ = msg.Ack()
		return
	}
	userID, left, ok := employeeState(evt)
	if !ok {
		_ = msg.Ack()
		return
	}
	ctx, cancel := context.WithTimeout(c.svcCtx, 20*time.Second)
	defer cancel()
	if err := c.riders.FollowEmployee(ctx, evt.TenantID, userID, left); err != nil {
		c.log.Warn("employee upserted: rider not updated", zap.Error(err))
		_ = msg.NakWithDelay(15 * time.Second)
		return
	}
	_ = msg.Ack()
}
