// Package policy reads Yap's policy file: who may connect, who administers,
// whether anyone may create rooms, and the standing rooms a team keeps.
//
//	access:                    # who may connect; "*" admits every person the provider accepts
//	  - group:my-team
//	  - user:asmith
//	admins: [jdoe]             # archive rooms, reassign names, see every room
//	create_rooms: anyone       # or: admins
//	rooms:
//	  general:
//	    topic: Everything that has no room of its own
//	  risk-review:
//	    private: true
//	    members: [group:risk, user:jdoe]
//	    wake: mentions         # or: off, a quiet room
//
// A file with mistakes is refused as a whole; [Holder] keeps the last good one
// in force.
package policy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/apology-is-policy/yap/internal/name"
)

// Principal is whom a rule is checked against: the caller, or the owner of a
// name that is mentioned.
type Principal struct {
	User   string
	Groups []string
	Person bool
}

// Entry is one line of an access, admins or members list.
type Entry struct {
	Kind  string // "*", "user" or "group"
	Value string
}

func (e Entry) String() string {
	if e.Kind == "*" {
		return "*"
	}
	return e.Kind + ":" + e.Value
}

// Room is a standing room.
type Room struct {
	Name    string
	Topic   string
	Private bool
	Members []Entry
	Quiet   bool
}

// Policy is a checked policy file.
type Policy struct {
	Access      []Entry
	Admins      []Entry
	AdminsOnly  bool // create_rooms: admins
	Rooms       map[string]Room
	Source      string    // the path, or "" for the built-in default
	Digest      string    // SHA-256 of the file, hex
	Raw         []byte    // the file as it was read
	LoadedAt    time.Time // when this policy came into force
	defaultFile bool
}

// Default admits every person and lets anyone create rooms. It is used when no
// policy file is configured.
func Default() *Policy {
	return &Policy{
		Access:      []Entry{{Kind: "*"}},
		Rooms:       map[string]Room{},
		LoadedAt:    time.Now(),
		defaultFile: true,
	}
}

// IsDefault reports whether this is the built-in default policy.
func (p *Policy) IsDefault() bool { return p.defaultFile }

func matches(es []Entry, who Principal, star bool) bool {
	for _, e := range es {
		switch e.Kind {
		case "*":
			if star && who.Person {
				return true
			}
		case "user":
			if e.Value == who.User {
				return true
			}
		case "group":
			if slices.Contains(who.Groups, e.Value) {
				return true
			}
		}
	}
	return false
}

// Admits reports whether who may connect at all. "*" admits people only; a
// service account must be named, or be in a named group.
func (p *Policy) Admits(who Principal) bool { return matches(p.Access, who, true) }

// IsAdmin reports whether who administers Yap.
func (p *Policy) IsAdmin(who Principal) bool { return matches(p.Admins, who, false) }

// MayCreateRooms reports whether who may create rooms at runtime.
func (p *Policy) MayCreateRooms(who Principal) bool {
	return !p.AdminsOnly || p.IsAdmin(who)
}

// RoomAdmits reports whether who may enter the standing private room r.
func (p *Policy) RoomAdmits(r Room, who Principal) bool {
	return !r.Private || matches(r.Members, who, false)
}

type fileRoom struct {
	Topic   string   `yaml:"topic"`
	Private bool     `yaml:"private"`
	Members []string `yaml:"members"`
	Wake    string   `yaml:"wake"`
}

type file struct {
	Access      []string            `yaml:"access"`
	Admins      []string            `yaml:"admins"`
	CreateRooms string              `yaml:"create_rooms"`
	Rooms       map[string]fileRoom `yaml:"rooms"`
}

// Parse checks a policy file's contents.
func Parse(data []byte) (*Policy, error) {
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		if err.Error() == "EOF" {
			return nil, fmt.Errorf("the file is empty")
		}
		return nil, err
	}
	p := &Policy{Rooms: map[string]Room{}}
	var err error
	if len(f.Access) == 0 {
		return nil, fmt.Errorf(`access: list who may connect, for example ["*"] or [group:my-team]`)
	}
	if p.Access, err = entries("access", f.Access, true); err != nil {
		return nil, err
	}
	if p.Admins, err = entries("admins", f.Admins, false); err != nil {
		return nil, err
	}
	switch f.CreateRooms {
	case "", "anyone":
	case "admins":
		p.AdminsOnly = true
	default:
		return nil, fmt.Errorf("create_rooms: %q is neither anyone nor admins", f.CreateRooms)
	}
	for raw, fr := range f.Rooms {
		n, err := name.Room(raw)
		if err != nil || n != raw {
			return nil, fmt.Errorf("rooms: %q: room names are lowercase, 1-40 characters of letters, digits, - and _", raw)
		}
		r := Room{Name: n, Topic: strings.TrimSpace(fr.Topic), Private: fr.Private}
		if len(r.Topic) > 200 {
			return nil, fmt.Errorf("rooms: %s: the topic is longer than 200 characters", n)
		}
		switch fr.Wake {
		case "", "mentions":
		case "off":
			r.Quiet = true
		default:
			return nil, fmt.Errorf("rooms: %s: wake: %q is neither mentions nor off", n, fr.Wake)
		}
		if len(fr.Members) > 0 && !fr.Private {
			return nil, fmt.Errorf("rooms: %s: members are only for private rooms; add private: true", n)
		}
		if fr.Private && len(fr.Members) == 0 {
			return nil, fmt.Errorf("rooms: %s: a private room needs members", n)
		}
		if r.Members, err = entries("rooms: "+n+": members", fr.Members, false); err != nil {
			return nil, err
		}
		p.Rooms[n] = r
	}
	sum := sha256.Sum256(data)
	p.Digest = hex.EncodeToString(sum[:])
	p.Raw = append([]byte(nil), data...)
	return p, nil
}

func entries(field string, raw []string, starOK bool) ([]Entry, error) {
	var out []Entry
	for _, s := range raw {
		s = strings.TrimSpace(s)
		switch {
		case s == "*":
			if !starOK {
				return nil, fmt.Errorf(`%s: "*" is allowed only in access`, field)
			}
			out = append(out, Entry{Kind: "*"})
		case strings.HasPrefix(s, "group:"):
			g := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "group:")))
			if g == "" || strings.ContainsAny(g, " \t") {
				return nil, fmt.Errorf("%s: %q is not a group name", field, s)
			}
			out = append(out, Entry{Kind: "group", Value: g})
		default:
			// Usernames are matched as the provider gives them, lowercase.
			u := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "user:")))
			if u == "" || strings.ContainsAny(u, " \t@#:") {
				return nil, fmt.Errorf("%s: %q is not a username", field, s)
			}
			out = append(out, Entry{Kind: "user", Value: u})
		}
	}
	return out, nil
}

// ParseMembers parses member entries as the policy file writes them, such as
// "group:risk" or "user:jdoe".
func ParseMembers(raw []string) ([]Entry, error) { return entries("members", raw, false) }

// MatchMembers reports whether who matches one of the entries.
func MatchMembers(es []Entry, who Principal) bool { return matches(es, who, false) }

// RoomNames returns the standing rooms' names, sorted.
func (p *Policy) RoomNames() []string {
	out := make([]string, 0, len(p.Rooms))
	for n := range p.Rooms {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Holder keeps the policy in force and reloads it when the file changes.
type Holder struct {
	path string
	mu   sync.RWMutex
	cur  *Policy
	// The last refusal, shown in the explorer.
	lastErr   string
	lastErrAt time.Time
	lastData  []byte
	apply     func(*Policy) error
}

// Load reads the policy file at path, or uses the default when path is "".
// apply is called with every policy before it comes into force, starting with
// the first; if it fails, the policy is refused.
func Load(path string, apply func(*Policy) error) (*Holder, error) {
	h := &Holder{path: path, apply: apply}
	if path == "" {
		p := Default()
		if apply != nil {
			if err := apply(p); err != nil {
				return nil, err
			}
		}
		h.cur = p
		return h, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	p, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("policy %s: %w", path, err)
	}
	p.Source, p.LoadedAt = path, time.Now()
	if apply != nil {
		if err := apply(p); err != nil {
			return nil, fmt.Errorf("policy %s: %w", path, err)
		}
	}
	h.cur, h.lastData = p, data
	return h, nil
}

// Current returns the policy in force.
func (h *Holder) Current() *Policy {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cur
}

// LastError returns the last refusal of a changed file, if the file has not
// been accepted since.
func (h *Holder) LastError() (string, time.Time) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.lastErr, h.lastErrAt
}

// Reload reads the file again and puts it in force if it changed and is
// valid. It reports whether the policy changed.
func (h *Holder) Reload() (bool, error) {
	if h.path == "" {
		return false, nil
	}
	data, err := os.ReadFile(h.path)
	if err != nil {
		return false, h.refuse(err)
	}
	h.mu.RLock()
	same := bytes.Equal(data, h.lastData)
	h.mu.RUnlock()
	if same {
		return false, nil
	}
	p, err := Parse(data)
	if err == nil && h.apply != nil {
		err = h.apply(p)
	}
	if err != nil {
		h.mu.Lock()
		h.lastData = data // don't report the same mistake every poll
		h.mu.Unlock()
		return false, h.refuse(err)
	}
	p.Source, p.LoadedAt = h.path, time.Now()
	h.mu.Lock()
	h.cur, h.lastData, h.lastErr, h.lastErrAt = p, data, "", time.Time{}
	h.mu.Unlock()
	return true, nil
}

func (h *Holder) refuse(err error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastErr, h.lastErrAt = err.Error(), time.Now()
	return fmt.Errorf("policy %s refused, the previous one stays in force: %w", h.path, err)
}

// Watch reloads the file every interval until ctx ends.
func (h *Holder) Watch(ctx context.Context, interval time.Duration, log *slog.Logger) {
	if h.path == "" {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			changed, err := h.Reload()
			if err != nil {
				log.Error("policy", "err", err)
			} else if changed {
				log.Info("policy reloaded", "path", h.path, "digest", h.Current().Digest[:12])
			}
		}
	}
}
