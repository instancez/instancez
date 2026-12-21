package domain

import "testing"

func TestRolesAPIList(t *testing.T) {
	if got := DefaultRoles().APIList(); got != "anon, authenticated, service_role" {
		t.Errorf("got %q", got)
	}
	if got := (Roles{Authenticator: "a", Seed: "s"}).APIList(); got != ", , " {
		t.Errorf("zero roles: got %q", got)
	}
}
