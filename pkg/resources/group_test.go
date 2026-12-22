package resources

import (
	"encoding/json"
	"strings"
	"testing"
)

func groupTestGID(n int) *int { return &n }

func TestGroupSpecNormalize(t *testing.T) {
	for _, s := range []GroupSpec{
		{Name: "docker"},
		{Name: "docker", GID: groupTestGID(0)},
		{Name: "docker", GID: groupTestGID(4294967294)},
		{Name: "docker", System: true},
		{Name: "docker", System: true, GID: groupTestGID(4701)},
	} {
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	for _, tc := range []struct {
		spec GroupSpec
		want string
	}{
		{GroupSpec{Name: "docker", GID: groupTestGID(-1)}, "gid -1 must be from 0 to 4294967294"},
		{GroupSpec{Name: "docker", GID: groupTestGID(4294967295)}, "gid 4294967295 must be from 0 to 4294967294"},
		{GroupSpec{Name: "my group"}, `group "my group" must be a user or group name: `},
		{GroupSpec{Name: "123"}, `group "123" must be a user or group name: `},
		{GroupSpec{}, `group "" must be a user or group name: `},
	} {
		err := tc.spec.Normalize()
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%+v: error %v, want %q", tc.spec, err, tc.want)
		}
	}
}

// TestGroupSpecJSON: gid 0 is kept apart from an unset gid through the
// stored spec.
func TestGroupSpecJSON(t *testing.T) {
	for _, tc := range []struct {
		spec GroupSpec
		want string
	}{
		{GroupSpec{Name: "g"}, `{"name":"g"}`},
		{GroupSpec{Name: "g", GID: groupTestGID(0)}, `{"name":"g","gid":0}`},
		{GroupSpec{Name: "g", GID: groupTestGID(4701), System: true}, `{"name":"g","gid":4701,"system":true}`},
	} {
		raw, err := json.Marshal(tc.spec)
		if err != nil || string(raw) != tc.want {
			t.Errorf("%+v: %s, %v, want %s", tc.spec, raw, err, tc.want)
		}
		s, err := Group.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := json.Marshal(s); string(again) != tc.want {
			t.Errorf("%s decodes to %s", raw, again)
		}
	}
}

func TestGroupObservedOnlyManagedGID(t *testing.T) {
	for _, tc := range []struct {
		spec GroupSpec
		want string
	}{
		{GroupSpec{Name: "g"}, `{}`},
		{GroupSpec{Name: "g", System: true}, `{}`},
		{GroupSpec{Name: "g", GID: groupTestGID(4701)}, `{"gid":999}`},
		{GroupSpec{Name: "g", GID: groupTestGID(0)}, `{"gid":999}`},
	} {
		raw, _ := json.Marshal(managedGroup(&tc.spec, 999))
		if string(raw) != tc.want {
			t.Errorf("%+v: %s, want %s", tc.spec, raw, tc.want)
		}
	}
	// A group observed with gid 0, which the spec wants: Read and Desired
	// agree, so root's group converges.
	s := GroupSpec{Name: "root", GID: groupTestGID(0)}
	read, _ := json.Marshal(managedGroup(&s, 0))
	desired, _ := json.Marshal(groupObserved{GID: s.GID})
	if string(read) != `{"gid":0}` || string(read) != string(desired) {
		t.Errorf("gid 0: read %s, desired %s", read, desired)
	}
}

func TestGroupaddArgs(t *testing.T) {
	for _, tc := range []struct {
		spec GroupSpec
		want string
	}{
		{GroupSpec{Name: "app"}, "app"},
		{GroupSpec{Name: "app", GID: groupTestGID(4701)}, "--gid 4701 app"},
		{GroupSpec{Name: "app", System: true}, "--system app"},
		{GroupSpec{Name: "app", System: true, GID: groupTestGID(0)}, "--system --gid 0 app"},
	} {
		if got := strings.Join(groupaddArgs(&tc.spec), " "); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.spec, got, tc.want)
		}
	}
}

// TestUserNeedsItsPrimaryGroup: a user needs the group resource of its
// name, as the group type names and identifies it.
func TestUserNeedsItsPrimaryGroup(t *testing.T) {
	got := User.Needs(&UserSpec{Name: "app"})
	if len(got) != 1 || got[0].Type != Group.Name || got[0].ID != Group.ID(&GroupSpec{Name: "app"}) || got[0].What != "its primary group" {
		t.Fatalf("needs %+v", got)
	}
}

// The group that lets the user tend connects as run sudo is not deleted.
func TestRefuseAdminGroup(t *testing.T) {
	for _, tc := range []struct {
		name, members, login string
		refused              bool
	}{
		{"sudo", "ubuntu,dev", "dev", true},
		{"wheel", "dev", "dev", true},
		{"admin", "dev", "dev", true},
		{"sudo", "ubuntu", "dev", false},
		{"sudo", "", "dev", false},
		{"docker", "dev", "dev", false},
		{"wheel", "root", "root", false},
	} {
		err := refuseAdminGroup(tc.name, strings.Split(tc.members, ","), tc.login)
		if (err != nil) != tc.refused {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
