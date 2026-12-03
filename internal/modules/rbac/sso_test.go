package rbac

import (
	"testing"

	"github.com/bengobox/logistics-service/internal/rolesync"
)

// Every system role is pushed under an SSO code that maps straight back to it, scope logistics; the
// administrator carries every permission and is never auth's own admin code.
func TestSSOCatalogueRoundTrips(t *testing.T) {
	all := []string{"logistics.tasks.view", "logistics.fleet.manage", "logistics.tasks.override"}
	cat := ssoCatalogue(all)
	roles := SystemRoles()
	if len(cat) != len(roles) {
		t.Fatalf("%d roles pushed, %d system roles", len(cat), len(roles))
	}
	for i, r := range cat {
		local := roles[i]
		if r.Code == "admin" || r.Scope != "logistics" || r.Name == "" || r.Customer {
			t.Errorf("pushed %+v", r)
		}
		if got := SystemRoleForSSO(r.Code); got != local.Code {
			t.Errorf("SSO %s maps to %q, want %s", r.Code, got, local.Code)
		}
		want := len(local.Permissions)
		if local.Permissions == nil {
			want = len(all)
		}
		if len(r.Permissions) != want {
			t.Errorf("%s: %d permissions, want %d", r.Code, len(r.Permissions), want)
		}
	}
	if _, err := rolesync.Payload("logistics", cat); err != nil {
		t.Fatal(err)
	}
	// auth's own admin role still grants nothing through the mapping (tenant admins pass before it).
	if got := SystemRoleForSSO("admin"); got != "" {
		t.Errorf("admin maps to %q", got)
	}
}
