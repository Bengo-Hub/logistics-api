package fleet

import (
	"context"
	"fmt"
	"maps"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/ent/fleetmember"
	entuser "github.com/bengobox/logistics-service/internal/ent/user"
)

// metaSuspendedByExit marks a staff rider who was suspended because they left the company, so a
// return to staff brings them back. A rider somebody suspended by hand carries no mark.
const metaSuspendedByExit = "suspended_by_exit"

// FollowEmployee keeps a staff rider in step with their employee record in erp-api: a person who has
// left gets no more jobs, and one taken back on staff rides again when the exit was the reason they
// stopped. Freelance riders are not touched, they may ride after a job in the company. Repeating a
// call changes nothing, and a rider an admin activated after the exit stays active.
func (s *Service) FollowEmployee(ctx context.Context, tenantID, authUserID uuid.UUID, left bool) error {
	members, err := s.client.FleetMember.Query().
		Where(fleetmember.TenantID(tenantID), fleetmember.HasUserWith(entuser.AuthServiceUserID(authUserID))).
		All(ctx)
	if err != nil {
		return fmt.Errorf("fleet: riders of employee: %w", err)
	}
	for _, m := range members {
		if !EmploymentOf(m).IsStaff() {
			continue
		}
		marked, _ := m.Metadata[metaSuspendedByExit].(bool)
		meta := maps.Clone(m.Metadata)
		switch {
		case left && !marked && m.Status != "suspended" && m.Status != "rejected":
			meta[metaSuspendedByExit] = true
			if _, err := s.suspend(ctx, m, meta); err != nil {
				return err
			}
			s.log.Info("staff rider suspended: left the company", zap.String("member_id", m.ID.String()))
		case !left && marked:
			delete(meta, metaSuspendedByExit)
			upd := s.client.FleetMember.UpdateOne(m).SetMetadata(meta)
			if m.Status == "suspended" {
				upd.SetStatus("active")
			}
			if err := upd.Exec(ctx); err != nil {
				return fmt.Errorf("fleet: bring rider back: %w", err)
			}
			s.statusChanged(ctx, tenantID)
			s.log.Info("staff rider active again: back on staff", zap.String("member_id", m.ID.String()))
		}
	}
	return nil
}
