package policy

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	p, err := Parse([]byte(`
access: [group:Dev, user:ASmith, "*"]
admins: [jdoe, group:ops]
create_rooms: admins
rooms:
  general: {topic: hi}
  risk: {private: true, members: [group:risk, user:jdoe], wake: off}
`))
	if err != nil {
		t.Fatal(err)
	}
	alice := Principal{User: "asmith", Person: true}
	svc := Principal{User: "svc", Groups: []string{"dev"}}
	stranger := Principal{User: "x", Person: true}
	robot := Principal{User: "robot"}
	switch {
	case !p.Admits(alice), !p.Admits(svc), !p.Admits(stranger), p.Admits(robot):
		t.Fatal("access")
	case !p.IsAdmin(Principal{User: "jdoe"}), !p.IsAdmin(Principal{User: "z", Groups: []string{"ops"}}), p.IsAdmin(alice):
		t.Fatal("admins")
	case p.MayCreateRooms(alice), !p.MayCreateRooms(Principal{User: "jdoe"}):
		t.Fatal("create_rooms")
	case !p.Rooms["risk"].Quiet || !p.Rooms["risk"].Private || p.Rooms["general"].Topic != "hi":
		t.Fatal("rooms")
	case !p.RoomAdmits(p.Rooms["risk"], Principal{User: "jdoe"}), p.RoomAdmits(p.Rooms["risk"], alice):
		t.Fatal("members")
	}
}

func TestParseRefuses(t *testing.T) {
	for _, bad := range []string{
		"",
		"access: []",
		"access: ['*']\nadmins: ['*']",
		"access: ['*']\ncreate_rooms: maybe",
		"access: ['*']\nrooms:\n  General: {}",
		"access: ['*']\nrooms:\n  x: {members: [user:a]}",
		"access: ['*']\nrooms:\n  x: {private: true}",
		"access: ['*']\nrooms:\n  x: {wake: always}",
		"access: ['*']\nunknown: 1",
		"access: ['user:a b']",
		"access: ['*']\nrooms:\n  x: {topic: " + strings.Repeat("t", 201) + "}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
}
