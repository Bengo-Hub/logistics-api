package events

import (
	"context"
	"database/sql"
	"fmt"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Publisher handles publishing logistics events via the transactional outbox pattern.
type Publisher struct {
	repo   eventslib.OutboxRepository
	logger *zap.Logger
}

// NewPublisher creates a new event publisher backed by the shared-events outbox.
func NewPublisher(sqlDB *sql.DB, logger *zap.Logger) *Publisher {
	return &Publisher{
		repo:   eventslib.NewSQLOutboxRepository(sqlDB),
		logger: logger.Named("events.publisher"),
	}
}

// OutboxRepo returns the outbox repository for use by the background publisher.
func (p *Publisher) OutboxRepo() eventslib.OutboxRepository {
	return p.repo
}

// publish writes an event to the outbox for background publishing to NATS.
func (p *Publisher) publish(ctx context.Context, tenantID uuid.UUID, aggregateType, eventType string, data map[string]interface{}) error {
	if p == nil {
		return nil
	}

	event := eventslib.NewEvent(eventType, aggregateType, uuid.New(), tenantID, data)

	tx, err := p.repo.BeginTx(ctx)
	if err != nil {
		p.logger.Error("failed to begin tx for event", zap.String("event_type", eventType), zap.Error(err))
		return fmt.Errorf("begin tx: %w", err)
	}

	if err := eventslib.CreateOutboxRecordInTx(ctx, tx, p.repo, event); err != nil {
		_ = tx.Rollback()
		p.logger.Error("failed to write event to outbox", zap.String("event_type", eventType), zap.Error(err))
		return fmt.Errorf("write outbox: %w", err)
	}

	if err := tx.Commit(); err != nil {
		p.logger.Error("failed to commit event", zap.String("event_type", eventType), zap.Error(err))
		return fmt.Errorf("commit: %w", err)
	}

	p.logger.Debug("event written to outbox",
		zap.String("event_type", eventType),
		zap.String("subject", event.Subject()))

	return nil
}

// --- Fleet Member Events ---

// FleetMemberEventData represents data for fleet member lifecycle events.
type FleetMemberEventData struct {
	MemberID   string `json:"member_id"`
	UserID     string `json:"user_id"`
	FleetID    string `json:"fleet_id"`
	UserEmail  string `json:"user_email"`
	UserName   string `json:"user_name"`
	TenantSlug string `json:"tenant_slug"`
	InviteCode string `json:"invite_code,omitempty"`
}

func (d FleetMemberEventData) toMap() map[string]interface{} {
	return map[string]interface{}{
		"member_id":   d.MemberID,
		"user_id":     d.UserID,
		"fleet_id":    d.FleetID,
		"user_email":  d.UserEmail,
		"user_name":   d.UserName,
		"tenant_slug": d.TenantSlug,
		"invite_code": d.InviteCode,
		"notification": map[string]interface{}{
			"target":          "rider",
			"recipient_email": d.UserEmail,
			"recipient_name":  d.UserName,
		},
	}
}

// Vehicle insurance events. notifications-api sends each one by email and WhatsApp to the rider on
// the vehicle (when there is one) and to the tenant contact.
const (
	EventVehicleInsuranceExpiring = "fleet.vehicle_insurance_expiring"
	EventVehicleInsuranceExpired  = "fleet.vehicle_insurance_expired"
)

// VehicleInsuranceEventData describes the vehicle, its policy and the rider on it.
type VehicleInsuranceEventData struct {
	VehicleID    string `json:"vehicle_id"`
	LicensePlate string `json:"license_plate"`
	VehicleType  string `json:"vehicle_type"`
	PolicyNo     string `json:"policy_no,omitempty"`
	Insurer      string `json:"insurer,omitempty"`
	ExpiresOn    string `json:"expires_on"` // YYYY-MM-DD in the reports timezone
	DaysLeft     int    `json:"days_left"`
	// Blocked: the vehicle is (or on expiry will be) taken off jobs under the tenant's policy.
	Blocked    bool   `json:"blocked"`
	TenantSlug string `json:"tenant_slug"`
	RiderName  string `json:"rider_name,omitempty"`
	RiderEmail string `json:"rider_email,omitempty"`
	RiderPhone string `json:"rider_phone,omitempty"`
}

// PublishVehicleInsurance publishes one of the EventVehicleInsurance* events.
func (p *Publisher) PublishVehicleInsurance(ctx context.Context, tenantID uuid.UUID, eventType string, d VehicleInsuranceEventData) error {
	return p.publish(ctx, tenantID, "logistics", eventType, map[string]interface{}{
		"vehicle_id":    d.VehicleID,
		"license_plate": d.LicensePlate,
		"vehicle_type":  d.VehicleType,
		"policy_no":     d.PolicyNo,
		"insurer":       d.Insurer,
		"expires_on":    d.ExpiresOn,
		"days_left":     d.DaysLeft,
		"blocked":       d.Blocked,
		"tenant_slug":   d.TenantSlug,
		"rider_name":    d.RiderName,
		"rider_email":   d.RiderEmail,
		"rider_phone":   d.RiderPhone,
	})
}

// Vehicle events. treasury-api keeps a cost centre for every vehicle of the business.
const (
	EventVehicleSaved   = "fleet.vehicle_saved"
	EventVehicleDeleted = "fleet.vehicle_deleted"
)

// VehicleEventData names a vehicle and its cost centre: Ref never changes, Code is the plate.
type VehicleEventData struct {
	VehicleID, Ref, Code, Name string
}

// PublishVehicle publishes one of the EventVehicle* events.
func (p *Publisher) PublishVehicle(ctx context.Context, tenantID uuid.UUID, eventType string, d VehicleEventData) error {
	return p.publish(ctx, tenantID, "logistics", eventType, map[string]interface{}{
		"tenant_id": tenantID.String(), "vehicle_id": d.VehicleID, "ref": d.Ref, "code": d.Code, "name": d.Name,
	})
}

// PublishFleetMemberInvited publishes a fleet.member_invited event.
func (p *Publisher) PublishFleetMemberInvited(ctx context.Context, tenantID uuid.UUID, data FleetMemberEventData) error {
	return p.publish(ctx, tenantID, "logistics", "fleet.member_invited", data.toMap())
}

// PublishFleetMemberApproved publishes a fleet.member_approved event.
func (p *Publisher) PublishFleetMemberApproved(ctx context.Context, tenantID uuid.UUID, data FleetMemberEventData) error {
	return p.publish(ctx, tenantID, "logistics", "fleet.member_approved", data.toMap())
}

// PublishFleetMemberSuspended publishes a fleet.member_suspended event.
func (p *Publisher) PublishFleetMemberSuspended(ctx context.Context, tenantID uuid.UUID, data FleetMemberEventData) error {
	return p.publish(ctx, tenantID, "logistics", "fleet.member_suspended", data.toMap())
}

// PublishFleetMemberKYCSubmitted publishes a fleet.member_kyc_submitted event.
// This notifies the tenant admin that a rider has uploaded KYC documents for review.
func (p *Publisher) PublishFleetMemberKYCSubmitted(ctx context.Context, tenantID uuid.UUID, data FleetMemberEventData) error {
	return p.publish(ctx, tenantID, "logistics", "fleet.member_kyc_submitted", data.toMap())
}

// PublishFleetMemberRejected publishes a fleet.member_rejected event.
func (p *Publisher) PublishFleetMemberRejected(ctx context.Context, tenantID uuid.UUID, data FleetMemberEventData) error {
	return p.publish(ctx, tenantID, "logistics", "fleet.member_rejected", data.toMap())
}

// PublishFleetMemberExpired publishes a fleet.member_expired event.
// Sent when a pending rider's application is auto-cleaned after 7 days.
func (p *Publisher) PublishFleetMemberExpired(ctx context.Context, tenantID uuid.UUID, data FleetMemberEventData) error {
	return p.publish(ctx, tenantID, "logistics", "fleet.member_expired", data.toMap())
}

// --- Task Lifecycle Events ---

// TaskEventData represents data for task lifecycle events.
type TaskEventData struct {
	TaskID            string  `json:"task_id"`
	TrackingCode      string  `json:"tracking_code"`
	ExternalReference string  `json:"external_reference,omitempty"`
	Status            string  `json:"status"`
	PreviousStatus    string  `json:"previous_status,omitempty"`
	FleetMemberID     string  `json:"fleet_member_id,omitempty"`
	RiderEmail        string  `json:"rider_email,omitempty"`
	RiderName         string  `json:"rider_name,omitempty"`
	SourceService     string  `json:"source_service,omitempty"`
	CashOnDelivery    float64 `json:"cash_on_delivery,omitempty"`
	CashCollected     bool    `json:"cash_collected,omitempty"`
	AmountCollected   float64 `json:"amount_collected,omitempty"`
	// OrderNumber is the source order's human number (ordering/POS), for notifications and boards.
	OrderNumber string `json:"order_number,omitempty"`
	// CollectionMethod/CollectionReference record how a cash-on-delivery order was paid at the
	// door ("cash", or "mpesa" with its confirmation code) so ordering books the right tender.
	CollectionMethod    string `json:"collection_method,omitempty"`
	CollectionReference string `json:"collection_reference,omitempty"`
	// RiderUserID is the rider's auth user id, so notifications can push to the rider's devices.
	RiderUserID string `json:"rider_user_id,omitempty"`
	// PickupName is where the rider collects the order (outlet name or address).
	PickupName string `json:"pickup_name,omitempty"`
	// RiderPhone lets the customer and outlet call the rider bringing the order.
	RiderPhone string `json:"rider_phone,omitempty"`
	// Reason explains a failed, cancelled, declined or unassigned delivery. It is sent as both
	// "reason" (ordering's cancelled handler) and "failure_reason" (ordering's failed handler and
	// the notifications delivery_failed template).
	Reason string `json:"reason,omitempty"`
	// Delivery details on task.completed. DeliveredVia is "code" (the customer's code was checked
	// by the server), "recipient" (no customer code; the recipient was named) or "override" (an
	// admin marked it delivered without the code, with OverrideReason). ConfirmedBy is "rider" or
	// "dispatcher" (who entered the code or recorded the override).
	DeliveredVia  string `json:"delivered_via,omitempty"`
	ConfirmedBy   string `json:"confirmed_by,omitempty"`
	RecipientName string `json:"recipient_name,omitempty"`
	// ProofPhoto says a doorstep photo was kept (the photo itself is private; read it with GET
	// /{tenant}/tasks/{id}/pod).
	ProofPhoto     bool   `json:"proof_photo,omitempty"`
	OverrideReason string `json:"override_reason,omitempty"`
	// DeliveredAt is when the order was handed over (RFC3339, UTC), on task.completed and
	// task.delivered.
	DeliveredAt string `json:"delivered_at,omitempty"`
	// EstimatedArrival is when the order is due at the customer (RFC3339, UTC): the task's
	// requested drop-off time, else its SLA due time. Omitted when neither is set.
	EstimatedArrival string `json:"estimated_arrival,omitempty"`

	// Customer identity, so notifications-api can write to the customer. Ordering owns the order
	// and its customer and the CRM (marketflow) owns customer identity; logistics keeps only what
	// the source order supplied, in the task metadata. A CRM-linked customer goes out as
	// CRMContactID alone (notifications looks the contact up in the CRM); an unlinked one as the
	// email, name and phone the order supplied. See toMap.
	CRMContactID  string `json:"crm_contact_id,omitempty"`
	CustomerEmail string `json:"customer_email,omitempty"`
	CustomerName  string `json:"customer_name,omitempty"`
	CustomerPhone string `json:"customer_phone,omitempty"`
}

func (d TaskEventData) toMap() map[string]interface{} {
	m := map[string]interface{}{
		"task_id":       d.TaskID,
		"tracking_code": d.TrackingCode,
		"status":        d.Status,
		"notification": map[string]interface{}{
			"target": "customer",
		},
	}
	if d.ExternalReference != "" {
		m["external_reference"] = d.ExternalReference
	}
	if d.PreviousStatus != "" {
		m["previous_status"] = d.PreviousStatus
	}
	if d.FleetMemberID != "" {
		m["fleet_member_id"] = d.FleetMemberID
	}
	if d.RiderEmail != "" {
		m["rider_email"] = d.RiderEmail
	}
	if d.RiderName != "" {
		m["rider_name"] = d.RiderName
	}
	if d.SourceService != "" {
		m["source_service"] = d.SourceService
	}
	if d.CashOnDelivery > 0 {
		m["cash_on_delivery"] = d.CashOnDelivery
		m["cash_collected"] = d.CashCollected
		m["amount_collected"] = d.AmountCollected
	}
	if d.OrderNumber != "" {
		m["order_number"] = d.OrderNumber
	}
	if d.CollectionMethod != "" {
		m["collection_method"] = d.CollectionMethod
	}
	if d.CollectionReference != "" {
		m["collection_reference"] = d.CollectionReference
	}
	if d.RiderUserID != "" {
		m["rider_user_id"] = d.RiderUserID
	}
	if d.PickupName != "" {
		m["pickup_name"] = d.PickupName
	}
	if d.RiderPhone != "" {
		m["rider_phone"] = d.RiderPhone
	}
	if d.Reason != "" {
		m["reason"] = d.Reason
		m["failure_reason"] = d.Reason
	}
	if d.DeliveredVia != "" {
		m["delivered_via"] = d.DeliveredVia
		m["code_verified"] = d.DeliveredVia == "code"
		m["delivery_override"] = d.DeliveredVia == "override"
	}
	if d.ConfirmedBy != "" {
		m["confirmed_by"] = d.ConfirmedBy
	}
	if d.RecipientName != "" {
		m["recipient_name"] = d.RecipientName
	}
	if d.ProofPhoto {
		m["proof_photo"] = true
	}
	if d.OverrideReason != "" {
		m["override_reason"] = d.OverrideReason
	}
	if d.DeliveredAt != "" {
		m["delivered_at"] = d.DeliveredAt
	}
	if d.EstimatedArrival != "" {
		m["estimated_arrival"] = d.EstimatedArrival
	}
	// The CRM is the source of truth for a linked customer, so their contact details are not
	// copied onto the event; producers send name, email and phone only for unlinked customers
	// (the same rule pos-api and library-api follow).
	if d.CRMContactID != "" {
		m["crm_contact_id"] = d.CRMContactID
	} else {
		if d.CustomerEmail != "" {
			m["customer_email"] = d.CustomerEmail
		}
		if d.CustomerName != "" {
			m["customer_name"] = d.CustomerName
		}
		if d.CustomerPhone != "" {
			m["customer_phone"] = d.CustomerPhone
		}
	}
	return m
}

// PublishTaskUnassigned publishes logistics.task.unassigned: the rider declined the job or the
// dispatcher took it back before pickup, so the task is open again and needs a rider.
func (p *Publisher) PublishTaskUnassigned(ctx context.Context, tenantID uuid.UUID, data TaskEventData) error {
	return p.publish(ctx, tenantID, "logistics", "task.unassigned", data.toMap())
}

// PublishTaskCreated publishes a logistics.task.created event. Consumers (e.g. ordering-backend)
// use this to track the task reactively instead of creating their own task record for the same
// order — see the documented-but-previously-unimplemented logistics.task.created integration.
func (p *Publisher) PublishTaskCreated(ctx context.Context, tenantID uuid.UUID, data TaskEventData) error {
	return p.publish(ctx, tenantID, "logistics", "task.created", data.toMap())
}

// PublishTaskAssigned publishes a logistics.task.assigned event.
func (p *Publisher) PublishTaskAssigned(ctx context.Context, tenantID uuid.UUID, data TaskEventData) error {
	return p.publish(ctx, tenantID, "logistics", "task.assigned", data.toMap())
}

// PublishTaskStatusChanged publishes a logistics.task.status_changed event.
func (p *Publisher) PublishTaskStatusChanged(ctx context.Context, tenantID uuid.UUID, data TaskEventData) error {
	eventType := fmt.Sprintf("task.%s", data.Status)
	return p.publish(ctx, tenantID, "logistics", eventType, data.toMap())
}

// PublishTaskCompleted publishes a logistics.task.completed event.
func (p *Publisher) PublishTaskCompleted(ctx context.Context, tenantID uuid.UUID, data TaskEventData) error {
	return p.publish(ctx, tenantID, "logistics", "task.completed", data.toMap())
}

// PublishTaskSLABreached publishes a logistics.task.sla_breached event.
func (p *Publisher) PublishTaskSLABreached(ctx context.Context, tenantID uuid.UUID, data TaskEventData) error {
	return p.publish(ctx, tenantID, "logistics", "task.sla_breached", data.toMap())
}

// --- Task ETA Events ---

// TaskETAEventData represents data for ETA update events.
type TaskETAEventData struct {
	TaskID            string  `json:"task_id"`
	TrackingCode      string  `json:"tracking_code"`
	ExternalReference string  `json:"external_reference,omitempty"`
	ETAMinutes        float64 `json:"eta_minutes"`
	DistanceKm        float64 `json:"distance_km"`
	RiderLat          float64 `json:"rider_lat"`
	RiderLng          float64 `json:"rider_lng"`
}

func (d TaskETAEventData) toMap() map[string]interface{} {
	m := map[string]interface{}{
		"task_id":       d.TaskID,
		"tracking_code": d.TrackingCode,
		"eta_minutes":   d.ETAMinutes,
		"distance_km":   d.DistanceKm,
		"rider_lat":     d.RiderLat,
		"rider_lng":     d.RiderLng,
		"notification": map[string]interface{}{
			"target": "customer",
		},
	}
	if d.ExternalReference != "" {
		m["external_reference"] = d.ExternalReference
	}
	return m
}

// PublishTaskETAUpdated publishes a logistics.task.eta.updated event.
func (p *Publisher) PublishTaskETAUpdated(ctx context.Context, tenantID uuid.UUID, data TaskETAEventData) error {
	return p.publish(ctx, tenantID, "logistics", "task.eta_updated", data.toMap())
}
