package fleet

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/ent"
	entfleet "github.com/bengobox/logistics-service/internal/ent/fleet"
	"github.com/bengobox/logistics-service/internal/ent/fleetmember"
	"github.com/bengobox/logistics-service/internal/ent/logisticsrole"
	entoutlet "github.com/bengobox/logistics-service/internal/ent/outlet"
	"github.com/bengobox/logistics-service/internal/ent/predicate"
	entuser "github.com/bengobox/logistics-service/internal/ent/user"
	"github.com/bengobox/logistics-service/internal/ent/userroleassignment"
	entvehicle "github.com/bengobox/logistics-service/internal/ent/vehicle"
	"github.com/bengobox/logistics-service/internal/modules/rbac"
	"github.com/bengobox/logistics-service/internal/platform/authapi"
	"github.com/bengobox/logistics-service/internal/platform/events"
	"github.com/bengobox/logistics-service/internal/platform/notify"
)

// InviteMemberRequest is the DTO for adding a rider to a fleet.
type InviteMemberRequest struct {
	UserID     uuid.UUID   `json:"user_id"`
	FleetID    uuid.UUID   `json:"fleet_id,omitempty"`
	IDNumber   string      `json:"id_number,omitempty"`
	LicenseNo  string      `json:"license_no,omitempty"`
	Employment *Employment `json:"employment,omitempty"`
}

// Service handles fleet and fleet member business logic.
type Service struct {
	client    *ent.Client
	log       *zap.Logger
	publisher *events.Publisher
	onChange  func(ctx context.Context, tenantID uuid.UUID)
	// Internal rider onboarding (SetAccounts).
	auth        *authapi.Client
	mail        *notify.Client
	riderAppURL string
	books       Books // costs of vehicles (SetBooks)
}

// OnStatusChange registers a callback run after a rider's status may have changed (the task
// intake fleet gate drops its cached answer).
func (s *Service) OnStatusChange(fn func(ctx context.Context, tenantID uuid.UUID)) { s.onChange = fn }

func (s *Service) statusChanged(ctx context.Context, tenantID uuid.UUID) {
	if s.onChange != nil {
		s.onChange(ctx, tenantID)
	}
}

// NewService creates a new fleet service.
func NewService(client *ent.Client, log *zap.Logger, publisher *events.Publisher) *Service {
	return &Service{
		client:    client,
		log:       log.Named("fleet.service"),
		publisher: publisher,
	}
}

// resolveUserInfo looks up user email and name from the local User table.
func (s *Service) resolveUserInfo(ctx context.Context, userID uuid.UUID) (email, name string) {
	u, err := s.client.User.Get(ctx, userID)
	if err != nil {
		s.log.Warn("could not resolve user for event", zap.String("user_id", userID.String()), zap.Error(err))
		return "", ""
	}
	return u.Email, u.FullName
}

// resolveTenantSlug looks up the tenant slug from a fleet member's fleet.
func (s *Service) resolveTenantSlug(ctx context.Context, fleetID uuid.UUID) string {
	fl, err := s.client.Fleet.Get(ctx, fleetID)
	if err != nil {
		return ""
	}
	return fl.TenantSlug
}

// GetOrCreateFleet returns the tenant's active fleet, creating one if none exists.
func (s *Service) GetOrCreateFleet(ctx context.Context, tenantID uuid.UUID, tenantSlug string) (*ent.Fleet, error) {
	fl, err := s.client.Fleet.Query().
		Where(entfleet.TenantID(tenantID), entfleet.Status("active")).
		WithMembers(func(q *ent.FleetMemberQuery) {
			q.Limit(100)
		}).
		First(ctx)
	if err == nil {
		return s.healFleetSlug(ctx, fl, tenantSlug), nil
	}
	if !ent.IsNotFound(err) {
		return nil, fmt.Errorf("fleet: query: %w", err)
	}

	slug := s.tenantSlugFor(ctx, tenantID, tenantSlug)

	fl, err = s.client.Fleet.Create().
		SetTenantID(tenantID).
		SetTenantSlug(slug).
		SetName("Default Fleet").
		SetType("internal").
		SetStatus("active").
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: create default: %w", err)
	}
	s.log.Info("created default fleet", zap.String("fleet_id", fl.ID.String()))
	return fl, nil
}

// ListMembers returns fleet members for a tenant.
// ServesOutlet keeps riders who deliver for outlet: those whose metadata.outlet_ids names it, and
// those with no outlets set (they serve the whole tenant until a manager assigns them).
func ServesOutlet(outlet uuid.UUID) predicate.FleetMember {
	return predicate.FleetMember(func(s *entsql.Selector) {
		col := s.C(fleetmember.FieldMetadata)
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("(coalesce(" + col + "->'" + MetaOutletIDs + "', '[]'::jsonb) = '[]'::jsonb OR " +
				col + "->'" + MetaOutletIDs + "' @> jsonb_build_array(")
			b.Arg(outlet.String())
			b.WriteString("::text))")
		}))
	})
}

// ListMembers lists the tenant's riders; outlet (uuid.Nil for all) keeps those serving it.
func (s *Service) ListMembers(ctx context.Context, tenantID uuid.UUID, status, search string, limit, offset int, outlet uuid.UUID) ([]*ent.FleetMember, int, error) {
	q := s.client.FleetMember.Query().Where(fleetmember.TenantID(tenantID))
	if outlet != uuid.Nil {
		q = q.Where(ServesOutlet(outlet))
	}

	// status is one value or several comma-separated ("pending,pending_review" lists everyone
	// waiting for approval).
	if status != "" {
		if strings.Contains(status, ",") {
			q = q.Where(fleetmember.StatusIn(strings.Split(status, ",")...))
		} else {
			q = q.Where(fleetmember.Status(status))
		}
	}
	if search != "" {
		q = q.Where(fleetmember.HasUserWith(
			entuser.Or(
				entuser.FullNameContainsFold(search),
				entuser.EmailContainsFold(search),
				entuser.PhoneContainsFold(search),
			),
		))
	}
	total, _ := q.Clone().Count(ctx)
	members, err := q.
		WithVehicle().
		WithUser().
		Order(ent.Desc(fleetmember.FieldCreatedAt)).
		Limit(limit).
		Offset(offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("fleet: list members: %w", err)
	}
	return members, total, nil
}

// CountActiveMembers returns the tenant's fleet head-count for subscription structural-limit
// gating (max_riders): every member that occupies a seat — i.e. everything except rejected
// invites, which never actually joined the fleet.
func (s *Service) CountActiveMembers(ctx context.Context, tenantID uuid.UUID) (int, error) {
	return s.client.FleetMember.Query().
		Where(
			fleetmember.TenantID(tenantID),
			fleetmember.StatusNEQ("rejected"),
		).
		Count(ctx)
}

// GetMember returns a specific fleet member.
func (s *Service) GetMember(ctx context.Context, tenantID, memberID uuid.UUID) (*ent.FleetMember, error) {
	m, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		WithVehicle().
		WithUser().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("fleet: member not found")
		}
		return nil, fmt.Errorf("fleet: get member: %w", err)
	}
	return m, nil
}

// InviteByEmailRequest is the simplified DTO for inviting a rider by email.
type InviteByEmailRequest struct {
	Email      string      `json:"email"`
	IDNumber   string      `json:"id_number,omitempty"`
	FirstName  string      `json:"first_name,omitempty"`
	LastName   string      `json:"last_name,omitempty"`
	Phone      string      `json:"phone,omitempty"`
	LicenseNo  string      `json:"license_no,omitempty"`
	Employment *Employment `json:"employment,omitempty"`
}

// fullName joins the invite's first and last name, or returns "" when neither is set.
func (r InviteByEmailRequest) fullName() string {
	return strings.TrimSpace(strings.TrimSpace(r.FirstName) + " " + strings.TrimSpace(r.LastName))
}

// InviteMemberByEmail invites a rider using just email and ID number.
// Creates a stub User if one doesn't exist for the tenant.
func (s *Service) InviteMemberByEmail(ctx context.Context, tenantID uuid.UUID, tenantSlug string, req InviteByEmailRequest) (*ent.FleetMember, error) {
	// Look up existing user by email + tenant
	existing, err := s.client.User.Query().
		Where(entuser.TenantID(tenantID), entuser.Email(req.Email)).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("fleet: query user by email: %w", err)
	}

	name := req.fullName()
	var userID uuid.UUID
	if existing != nil {
		userID = existing.ID
		// Fill in the name and phone the admin typed when the profile has none yet
		// (stub users carry their email as the name until they register).
		upd := existing.Update()
		changed := false
		if name != "" && (existing.FullName == "" || existing.FullName == existing.Email) {
			upd.SetFullName(name)
			changed = true
		}
		if req.Phone != "" && existing.Phone == "" {
			upd.SetPhone(req.Phone)
			changed = true
		}
		if changed {
			if err := upd.Exec(ctx); err != nil {
				return nil, fmt.Errorf("fleet: update invited user: %w", err)
			}
		}
	} else {
		if name == "" {
			name = req.Email // placeholder until SSO registration
		}
		create := s.client.User.Create().
			SetTenantID(tenantID).
			SetEmail(req.Email).
			SetFullName(name).
			SetStatus("invited").
			SetSyncStatus("pending")
		if req.Phone != "" {
			create.SetPhone(req.Phone)
		}
		stub, createErr := create.Save(ctx)
		if createErr != nil {
			return nil, fmt.Errorf("fleet: create stub user: %w", createErr)
		}
		userID = stub.ID
		s.log.Info("stub user created for rider invite",
			zap.String("email", req.Email),
			zap.String("user_id", userID.String()),
		)
	}

	return s.InviteMember(ctx, tenantID, tenantSlug, InviteMemberRequest{
		UserID:     userID,
		IDNumber:   req.IDNumber,
		LicenseNo:  req.LicenseNo,
		Employment: req.Employment,
	})
}

// InviteMember adds a rider to the fleet in "pending" status.
func (s *Service) InviteMember(ctx context.Context, tenantID uuid.UUID, tenantSlug string, req InviteMemberRequest) (*ent.FleetMember, error) {
	// Check for duplicate membership
	existing, _ := s.client.FleetMember.Query().
		Where(fleetmember.TenantID(tenantID), fleetmember.UserID(req.UserID)).
		First(ctx)
	if existing != nil {
		return existing, nil
	}

	fleetID := req.FleetID
	if fleetID == uuid.Nil {
		fl, err := s.GetOrCreateFleet(ctx, tenantID, tenantSlug)
		if err != nil {
			return nil, err
		}
		fleetID = fl.ID
	}

	builder := s.client.FleetMember.Create().
		SetTenantID(tenantID).
		SetFleetID(fleetID).
		SetUserID(req.UserID).
		SetStatus("pending")

	if req.IDNumber != "" {
		builder.SetIDNumber(req.IDNumber)
	}
	if req.LicenseNo != "" {
		builder.SetLicenseNo(req.LicenseNo)
	}
	staff := false
	if req.Employment != nil {
		emp, err := req.Employment.Normalize()
		if err != nil {
			return nil, err
		}
		builder.SetMetadata(map[string]any{MetaEmployment: emp.ToMap()})
		// Staff riders are employees HR has already vetted: no KYC review, they start active.
		if emp.IsStaff() {
			staff = true
			builder.SetStatus("active")
		}
	}

	m, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: invite member: %w", err)
	}
	if staff {
		s.ensureDriverRole(ctx, tenantID, req.UserID)
		s.statusChanged(ctx, tenantID)
	}

	s.log.Info("fleet member invited",
		zap.String("member_id", m.ID.String()),
		zap.String("user_id", req.UserID.String()),
	)

	s.publishInvited(ctx, tenantID, tenantSlug, m)
	return m, nil
}

// publishInvited emits fleet.member_invited, which notifications turns into the rider's
// sign-up email. Best effort: a publish failure never blocks onboarding.
func (s *Service) publishInvited(ctx context.Context, tenantID uuid.UUID, tenantSlug string, m *ent.FleetMember) {
	if s.publisher == nil {
		return
	}
	email, name := s.resolveUserInfo(ctx, m.UserID)
	if email == "" {
		return
	}
	if err := s.publisher.PublishFleetMemberInvited(ctx, tenantID, events.FleetMemberEventData{
		MemberID: m.ID.String(), UserID: m.UserID.String(),
		FleetID: m.FleetID.String(), UserEmail: email, UserName: name,
		TenantSlug: tenantSlug,
	}); err != nil {
		s.log.Warn("failed to publish fleet.member_invited", zap.Error(err))
	}
}

// Apply records a rider who signed up in the rider app without an invite: a pending freelance
// member the business approves or rejects on the Riders page (pending members not completed in
// 7 days are cleaned up). An existing membership is returned as it is.
func (s *Service) Apply(ctx context.Context, tenantID uuid.UUID, tenantSlug string, userID uuid.UUID) (*ent.FleetMember, error) {
	existing, err := s.client.FleetMember.Query().
		Where(fleetmember.TenantID(tenantID), fleetmember.UserID(userID)).
		First(ctx)
	if err == nil {
		return existing, nil
	}
	if !ent.IsNotFound(err) {
		return nil, fmt.Errorf("fleet: apply: %w", err)
	}
	fl, err := s.GetOrCreateFleet(ctx, tenantID, tenantSlug)
	if err != nil {
		return nil, err
	}
	m, err := s.client.FleetMember.Create().
		SetTenantID(tenantID).
		SetFleetID(fl.ID).
		SetUserID(userID).
		SetStatus("pending").
		SetMetadata(map[string]any{
			MetaEmployment: Employment{Type: EmploymentFreelance}.ToMap(),
			"source":       "self_signup",
		}).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: apply: %w", err)
	}
	s.log.Info("rider applied", zap.String("member_id", m.ID.String()), zap.String("user_id", userID.String()))
	return m, nil
}

// ApproveMember transitions a member from pending → approved → active.
func (s *Service) ApproveMember(ctx context.Context, tenantID, memberID uuid.UUID) (*ent.FleetMember, error) {
	m, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("fleet: member not found")
		}
		return nil, fmt.Errorf("fleet: get for approve: %w", err)
	}
	updated, err := s.client.FleetMember.UpdateOne(m).SetStatus("active").Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: approve: %w", err)
	}

	// Grant the rider the tenant's "driver" role so RBAC permits task status/POD
	// updates. Idempotent + non-fatal: never block onboarding on an RBAC hiccup.
	s.ensureDriverRole(ctx, tenantID, m.UserID)
	s.statusChanged(ctx, tenantID)

	// Publish fleet member approved event
	if s.publisher != nil {
		email, name := s.resolveUserInfo(ctx, m.UserID)
		if email != "" {
			if pubErr := s.publisher.PublishFleetMemberApproved(ctx, tenantID, events.FleetMemberEventData{
				MemberID: memberID.String(), UserID: m.UserID.String(),
				FleetID: m.FleetID.String(), UserEmail: email, UserName: name,
				TenantSlug: s.resolveTenantSlug(ctx, m.FleetID),
			}); pubErr != nil {
				s.log.Warn("failed to publish fleet.member_approved", zap.Error(pubErr))
			}
		}
	}

	return updated, nil
}

// ensureDriverRole assigns the platform "driver" logistics role to a user in the tenant if
// they don't already have it. This is what gives newly-activated riders the permissions
// (notably logistics.tasks.manage) they need for task status/POD updates. The driver
// role is one of rbac.SystemRoles, created here when missing. Idempotent and
// non-fatal: any failure is logged but does not block fleet onboarding.
func (s *Service) ensureDriverRole(ctx context.Context, tenantID, userID uuid.UUID) {
	role, err := s.client.LogisticsRole.Query().
		Where(logisticsrole.RoleCode(rbac.RoleDriver)).
		Only(ctx)
	if ent.IsNotFound(err) {
		// Before the seed has run on a fresh database: create the system roles.
		if eerr := rbac.EnsureSystemRoles(ctx, s.client); eerr == nil {
			role, err = s.client.LogisticsRole.Query().
				Where(logisticsrole.RoleCode(rbac.RoleDriver)).
				Only(ctx)
		}
	}
	if err != nil {
		s.log.Warn("could not resolve driver role for rider; skipping role assignment",
			zap.String("tenant_id", tenantID.String()),
			zap.String("user_id", userID.String()),
			zap.Error(err))
		return
	}

	assigned, err := s.client.UserRoleAssignment.Query().
		Where(
			userroleassignment.TenantID(tenantID),
			userroleassignment.UserID(userID),
			userroleassignment.RoleID(role.ID),
		).Exist(ctx)
	if err != nil {
		s.log.Warn("could not check existing driver role assignment",
			zap.String("user_id", userID.String()), zap.Error(err))
		return
	}
	if assigned {
		return
	}

	if _, err := s.client.UserRoleAssignment.Create().
		SetTenantID(tenantID).
		SetUserID(userID).
		SetRoleID(role.ID).
		SetAssignedBy(userID). // self-assigned at onboarding; no acting admin in context
		Save(ctx); err != nil {
		s.log.Warn("failed to assign driver role to rider",
			zap.String("user_id", userID.String()), zap.Error(err))
		return
	}

	s.log.Info("driver role assigned to rider",
		zap.String("tenant_id", tenantID.String()),
		zap.String("user_id", userID.String()),
		zap.String("role_id", role.ID.String()))
}

// SuspendMember transitions a member to suspended status.
func (s *Service) SuspendMember(ctx context.Context, tenantID, memberID uuid.UUID) (*ent.FleetMember, error) {
	m, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("fleet: member not found")
		}
		return nil, fmt.Errorf("fleet: get for suspend: %w", err)
	}
	return s.suspend(ctx, m, m.Metadata)
}

// suspend takes a loaded member off jobs, saves meta with it and tells the rider.
func (s *Service) suspend(ctx context.Context, m *ent.FleetMember, meta map[string]any) (*ent.FleetMember, error) {
	upd := s.client.FleetMember.UpdateOne(m).SetStatus("suspended")
	if meta != nil {
		upd.SetMetadata(meta)
	}
	updated, err := upd.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: suspend: %w", err)
	}
	s.statusChanged(ctx, m.TenantID)

	// Publish fleet member suspended event
	if s.publisher != nil {
		email, name := s.resolveUserInfo(ctx, m.UserID)
		if email != "" {
			if pubErr := s.publisher.PublishFleetMemberSuspended(ctx, m.TenantID, events.FleetMemberEventData{
				MemberID: m.ID.String(), UserID: m.UserID.String(),
				FleetID: m.FleetID.String(), UserEmail: email, UserName: name,
				TenantSlug: s.resolveTenantSlug(ctx, m.FleetID),
			}); pubErr != nil {
				s.log.Warn("failed to publish fleet.member_suspended", zap.Error(pubErr))
			}
		}
	}

	return updated, nil
}

// RejectMember rejects a pending rider application with a reason.
func (s *Service) RejectMember(ctx context.Context, tenantID, memberID uuid.UUID, reason string) (*ent.FleetMember, error) {
	m, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("fleet: member not found")
		}
		return nil, fmt.Errorf("fleet: get for reject: %w", err)
	}

	now := time.Now()
	updated, err := s.client.FleetMember.UpdateOne(m).
		SetStatus("rejected").
		SetRejectionReason(reason).
		SetReviewedAt(now).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: reject: %w", err)
	}
	s.statusChanged(ctx, tenantID)

	// Publish fleet member rejected event
	if s.publisher != nil {
		email, name := s.resolveUserInfo(ctx, m.UserID)
		if email != "" {
			if pubErr := s.publisher.PublishFleetMemberRejected(ctx, tenantID, events.FleetMemberEventData{
				MemberID: memberID.String(), UserID: m.UserID.String(),
				FleetID: m.FleetID.String(), UserEmail: email, UserName: name,
				TenantSlug: s.resolveTenantSlug(ctx, m.FleetID),
			}); pubErr != nil {
				s.log.Warn("failed to publish fleet.member_rejected", zap.Error(pubErr))
			}
		}
	}

	return updated, nil
}

// DeleteMember permanently removes a fleet member record.
// Used for cleaning up test invites or removing members who never completed onboarding.
func (s *Service) DeleteMember(ctx context.Context, tenantID, memberID uuid.UUID) error {
	m, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("fleet: member not found")
		}
		return fmt.Errorf("fleet: get for delete: %w", err)
	}

	// Delete the fleet member
	if err := s.client.FleetMember.DeleteOneID(m.ID).Exec(ctx); err != nil {
		return fmt.Errorf("fleet: delete member: %w", err)
	}
	s.deleteRidersVehicle(ctx, m.VehicleID)
	s.statusChanged(ctx, tenantID)

	s.log.Info("deleted fleet member",
		zap.String("member_id", memberID.String()),
		zap.String("tenant_id", tenantID.String()),
	)

	return nil
}

// deleteRidersVehicle removes the vehicle of a rider who is gone when the rider registered it on
// their own profile. One the business owns is a fleet asset and stays for the next rider.
func (s *Service) deleteRidersVehicle(ctx context.Context, vehicleID *uuid.UUID) {
	if vehicleID == nil {
		return
	}
	if v, err := s.client.Vehicle.Get(ctx, *vehicleID); err == nil && riderOwned(v) {
		_ = s.client.Vehicle.DeleteOne(v).Exec(ctx)
	}
}

// RateRiderRequest is the DTO for rating a rider after delivery.
type RateRiderRequest struct {
	TaskID         *uuid.UUID `json:"task_id,omitempty"`
	OrderID        string     `json:"order_id,omitempty"`
	CustomerUserID string     `json:"customer_user_id,omitempty"`
	Rating         int        `json:"rating"`
	Comment        string     `json:"comment,omitempty"`
}

// RateRider records a customer rating for a rider and updates the running average.
func (s *Service) RateRider(ctx context.Context, tenantID, memberID uuid.UUID, req RateRiderRequest) (*ent.RiderRating, error) {
	if req.Rating < 1 || req.Rating > 5 {
		return nil, fmt.Errorf("fleet: rating must be between 1 and 5")
	}

	// Verify member exists and belongs to tenant
	member, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("fleet: member not found")
		}
		return nil, fmt.Errorf("fleet: get member for rating: %w", err)
	}

	// Create the rating
	builder := s.client.RiderRating.Create().
		SetTenantID(tenantID).
		SetFleetMemberID(memberID).
		SetRating(req.Rating)

	if req.TaskID != nil {
		builder.SetTaskID(*req.TaskID)
	}
	if req.OrderID != "" {
		builder.SetOrderID(req.OrderID)
	}
	if req.CustomerUserID != "" {
		builder.SetCustomerUserID(req.CustomerUserID)
	}
	if req.Comment != "" {
		builder.SetComment(req.Comment)
	}

	rating, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: create rating: %w", err)
	}

	// Update running average on fleet member
	oldAvg := member.AverageRating
	oldCount := member.TotalRatings
	newCount := oldCount + 1
	newAvg := ((oldAvg * float64(oldCount)) + float64(req.Rating)) / float64(newCount)

	_, err = s.client.FleetMember.UpdateOne(member).
		SetAverageRating(newAvg).
		SetTotalRatings(newCount).
		Save(ctx)
	if err != nil {
		s.log.Error("failed to update rider average rating", zap.Error(err))
	}

	s.log.Info("rider rated",
		zap.String("member_id", memberID.String()),
		zap.Int("rating", req.Rating),
		zap.Float64("new_average", newAvg),
		zap.Int("total_ratings", newCount),
	)

	return rating, nil
}

// --- Courier / Batch Operations ---

// BatchInviteResult holds the result for a single invite in a batch operation.
type BatchInviteResult struct {
	Email  string           `json:"email"`
	Member *ent.FleetMember `json:"member,omitempty"`
	Error  string           `json:"error,omitempty"`
}

// BatchInviteByEmail invites multiple riders in a single operation.
// Returns results for each email (success or error).
func (s *Service) BatchInviteByEmail(ctx context.Context, tenantID uuid.UUID, tenantSlug string, requests []InviteByEmailRequest) []BatchInviteResult {
	results := make([]BatchInviteResult, 0, len(requests))
	for _, req := range requests {
		m, err := s.InviteMemberByEmail(ctx, tenantID, tenantSlug, req)
		result := BatchInviteResult{Email: req.Email}
		if err != nil {
			result.Error = err.Error()
		} else {
			result.Member = m
		}
		results = append(results, result)
	}
	return results
}

// CreateVehicleRequest defines fields for creating a new vehicle.
type CreateVehicleRequest struct {
	VehicleType  string `json:"vehicle_type"`
	Make         string `json:"make"`
	Model        string `json:"model"`
	LicensePlate string `json:"license_plate"`
	// ChassisNo is kept in metadata (as on the insurance certificate).
	ChassisNo string `json:"chassis_no,omitempty"`
	// Insurance records the policy with the vehicle (required to carry jobs for a motorised
	// vehicle when the tenant blocks uninsured vehicles).
	Insurance *InsuranceInput `json:"insurance,omitempty"`
	// MemberID links the new vehicle to this rider at once.
	MemberID *uuid.UUID `json:"member_id,omitempty"`
}

// CreateVehicle adds a vehicle to the fleet with its insurance, and links it to a rider when
// asked, in one transaction.
func (s *Service) CreateVehicle(ctx context.Context, tenantID, fleetID uuid.UUID, req CreateVehicleRequest, actor string) (*ent.Vehicle, error) {
	if fleetID == uuid.Nil {
		fl, err := s.client.Fleet.Query().
			Where(entfleet.TenantID(tenantID), entfleet.Status("active")).
			First(ctx)
		if err != nil {
			return nil, fmt.Errorf("fleet: no active fleet found")
		}
		fleetID = fl.ID
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: create vehicle: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	v, err := createVehicleInTx(ctx, tx, tenantID, fleetID, req, nil, actor)
	if err != nil {
		return nil, err
	}
	if req.MemberID != nil {
		m, err := tx.FleetMember.Query().
			Where(fleetmember.ID(*req.MemberID), fleetmember.TenantID(tenantID)).
			Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil, fmt.Errorf("fleet: member not found")
			}
			return nil, fmt.Errorf("fleet: create vehicle: %w", err)
		}
		if err := tx.FleetMember.UpdateOne(m).SetVehicleID(v.ID).Exec(ctx); err != nil {
			return nil, fmt.Errorf("fleet: link vehicle: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("fleet: create vehicle: %w", err)
	}
	s.vehicleSaved(ctx, v)

	s.log.Info("vehicle created",
		zap.String("vehicle_id", v.ID.String()),
		zap.String("type", v.VehicleType),
		zap.String("plate", v.LicensePlate),
		zap.Bool("insured", req.Insurance != nil),
		zap.Bool("linked", req.MemberID != nil),
	)
	return v, nil
}

// AssignVehicle links a vehicle to a rider, or unlinks it when vehicleID is uuid.Nil. Both must
// belong to the tenant and a vehicle rides with one rider at a time.
func (s *Service) AssignVehicle(ctx context.Context, tenantID, memberID, vehicleID uuid.UUID) error {
	m, err := s.client.FleetMember.Query().
		Where(fleetmember.ID(memberID), fleetmember.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("fleet: member not found")
		}
		return fmt.Errorf("fleet: assign vehicle: %w", err)
	}
	if vehicleID == uuid.Nil {
		return s.client.FleetMember.UpdateOne(m).ClearVehicleID().Exec(ctx)
	}
	if err := requireFreeVehicle(ctx, s.client, nil, tenantID, vehicleID, memberID); err != nil {
		return err
	}
	if err := s.client.FleetMember.UpdateOne(m).SetVehicleID(vehicleID).Exec(ctx); err != nil {
		return fmt.Errorf("fleet: assign vehicle: %w", err)
	}
	return nil
}

// UpdateVehicleRequest carries only the fields a caller may change; nil means "leave as is".
type UpdateVehicleRequest struct {
	VehicleType  *string `json:"vehicle_type,omitempty"`
	Make         *string `json:"make,omitempty"`
	Model        *string `json:"model,omitempty"`
	LicensePlate *string `json:"license_plate,omitempty"`
	Status       *string `json:"status,omitempty"`
	// ChassisNo is kept in metadata, "" removes it.
	ChassisNo *string `json:"chassis_no,omitempty"`
	// OutletID is the outlet a van sells for, "" when it no longer sells.
	OutletID *string `json:"outlet_id,omitempty"`
}

// UpdateVehicle applies a partial update to a tenant-owned vehicle.
func (s *Service) UpdateVehicle(ctx context.Context, tenantID, vehicleID uuid.UUID, req UpdateVehicleRequest) (*ent.Vehicle, error) {
	existing, err := s.client.Vehicle.Query().
		Where(entvehicle.ID(vehicleID), entvehicle.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("fleet: vehicle not found")
		}
		return nil, fmt.Errorf("fleet: get vehicle: %w", err)
	}

	upd := s.client.Vehicle.UpdateOne(existing)
	if req.VehicleType != nil {
		vt, verr := NormalizeVehicleType(*req.VehicleType)
		if verr != nil {
			return nil, verr
		}
		upd = upd.SetVehicleType(vt)
	}
	if req.Make != nil {
		upd = upd.SetMake(orUnknown(*req.Make))
	}
	if req.Model != nil {
		upd = upd.SetModel(orUnknown(*req.Model))
	}
	if req.LicensePlate != nil {
		plate := NormalizePlate(*req.LicensePlate)
		if plate == "" {
			return nil, fmt.Errorf("fleet: number plate is required")
		}
		upd = upd.SetLicensePlate(plate)
	}
	if req.Status != nil {
		upd = upd.SetStatus(*req.Status)
	}
	meta := map[string]any{}
	maps.Copy(meta, existing.Metadata)
	if req.ChassisNo != nil {
		delete(meta, MetaChassisNo)
		if chassis := strings.ToUpper(strings.TrimSpace(*req.ChassisNo)); chassis != "" {
			meta[MetaChassisNo] = chassis
		}
	}
	if req.OutletID != nil {
		delete(meta, MetaOutletID)
		if raw := strings.TrimSpace(*req.OutletID); raw != "" {
			id, err := uuid.Parse(raw)
			if err != nil {
				return nil, fmt.Errorf("fleet: unknown outlet")
			}
			// The outlet mirror here is only complete for tenants with active riders, so an outlet
			// it does not have is accepted; one it knows as another company's is not.
			foreign, err := s.client.Outlet.Query().Where(entoutlet.ID(id), entoutlet.TenantIDNEQ(tenantID)).Exist(ctx)
			if err != nil {
				return nil, fmt.Errorf("fleet: check outlet: %w", err)
			}
			if foreign {
				return nil, fmt.Errorf("fleet: unknown outlet")
			}
			meta[MetaOutletID] = id.String()
		}
	}
	if req.ChassisNo != nil || req.OutletID != nil {
		upd = upd.SetMetadata(meta)
	}

	v, err := upd.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, ErrPlateInUse
		}
		return nil, fmt.Errorf("fleet: update vehicle: %w", err)
	}
	s.vehicleSaved(ctx, v)
	return v, nil
}

// DeleteVehicle removes a tenant-owned vehicle, rejecting the delete (rather than letting a
// foreign-key error bubble up as an opaque 500) while it's still assigned to a fleet member.
func (s *Service) DeleteVehicle(ctx context.Context, tenantID, vehicleID uuid.UUID) error {
	existing, err := s.client.Vehicle.Query().
		Where(entvehicle.ID(vehicleID), entvehicle.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("fleet: vehicle not found")
		}
		return fmt.Errorf("fleet: get vehicle: %w", err)
	}

	inUse, err := s.client.FleetMember.Query().
		Where(fleetmember.TenantID(tenantID), fleetmember.VehicleID(vehicleID)).
		Exist(ctx)
	if err != nil {
		return fmt.Errorf("fleet: check vehicle assignment: %w", err)
	}
	if inUse {
		return fmt.Errorf("fleet: vehicle is still assigned to a rider — unassign it first")
	}

	if err := s.client.Vehicle.DeleteOne(existing).Exec(ctx); err != nil {
		return fmt.Errorf("fleet: delete vehicle: %w", err)
	}
	s.vehicleDeleted(ctx, existing)
	return nil
}

// tenantSlugFor is the tenant's real slug: the one the caller has, else the synced tenant row,
// else the tenant id as a last resort (never a usable slug; healed later by healFleetSlug).
func (s *Service) tenantSlugFor(ctx context.Context, tenantID uuid.UUID, given string) string {
	if given = strings.TrimSpace(given); given != "" && !isUUIDString(given) {
		return given
	}
	if t, err := s.client.Tenant.Get(ctx, tenantID); err == nil && strings.TrimSpace(t.Slug) != "" {
		return t.Slug
	}
	return tenantID.String()
}

// healFleetSlug replaces a fleet's placeholder slug (the tenant id, stored when the fleet was
// created without a slug) with the real one. Every slug-routed call made with the placeholder
// failed: notifications answered 404, so riders never got their sign-in email (Urban Loft,
// 2026-11-23), and rider app links pointed nowhere.
func (s *Service) healFleetSlug(ctx context.Context, fl *ent.Fleet, given string) *ent.Fleet {
	if fl == nil || (fl.TenantSlug != "" && !isUUIDString(fl.TenantSlug)) {
		return fl
	}
	slug := s.tenantSlugFor(ctx, fl.TenantID, given)
	if slug == "" || isUUIDString(slug) {
		return fl
	}
	upd, err := fl.Update().SetTenantSlug(slug).Save(ctx)
	if err != nil {
		s.log.Warn("fleet: slug not healed", zap.String("fleet_id", fl.ID.String()), zap.Error(err))
		return fl
	}
	upd.Edges = fl.Edges
	return upd
}

func isUUIDString(s string) bool {
	_, err := uuid.Parse(strings.TrimSpace(s))
	return err == nil
}
