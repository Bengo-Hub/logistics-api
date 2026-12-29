package consumers

import (
	"testing"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
)

func TestEmployeeState(t *testing.T) {
	tenant, login := uuid.New(), uuid.New()
	event := func(tenantID uuid.UUID, payload map[string]any) *eventslib.Event {
		return &eventslib.Event{TenantID: tenantID, Payload: payload}
	}
	for name, tc := range map[string]struct {
		evt      *eventslib.Event
		left, ok bool
	}{
		"on staff":  {event(tenant, map[string]any{"auth_user_id": login.String(), "terminated": false, "deleted": false}), false, true},
		"left":      {event(tenant, map[string]any{"auth_user_id": login.String(), "terminated": true}), true, true},
		"removed":   {event(tenant, map[string]any{"auth_user_id": login.String(), "deleted": true}), true, true},
		"no login":  {event(tenant, map[string]any{"terminated": true}), false, false},
		"no tenant": {event(uuid.Nil, map[string]any{"auth_user_id": login.String(), "terminated": true}), false, false},
		"no event":  {nil, false, false},
	} {
		id, left, ok := employeeState(tc.evt)
		if left != tc.left || ok != tc.ok || (ok && id != login) {
			t.Errorf("%s: login %s, left %v, ok %v", name, id, left, ok)
		}
	}
}
