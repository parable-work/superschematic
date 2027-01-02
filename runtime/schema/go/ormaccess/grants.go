package ormaccess

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// accessGrantRow is a typed row as access reads it, regardless of its Go field types.
type accessGrantRow struct {
	ID            string     `json:"id"`
	Holder        string     `json:"holder"`
	HolderKind    string     `json:"holderKind"`
	Role          string     `json:"role"`
	TargetType    string     `json:"targetType"`
	TargetID      string     `json:"targetId"`
	StartsAt      time.Time  `json:"startsAt"`
	EndsAt        *time.Time `json:"endsAt"`
	EndsWhenField *string    `json:"endsWhenField"`
	EndsWhenState *string    `json:"endsWhenState"`
	RevokedAt     *time.Time `json:"revokedAt"`
}

// GrantOf reads row, a typed row, as an access.Grant.
func GrantOf(row any) (access.Grant, error) {
	data, err := json.Marshal(row)
	if err != nil {
		return access.Grant{}, err
	}
	var read accessGrantRow
	if err := json.Unmarshal(data, &read); err != nil {
		return access.Grant{}, fmt.Errorf("orm: read a grant: %w", err)
	}
	grant := access.Grant{ID: read.ID, Holder: read.Holder, HolderKind: read.HolderKind, Role: read.Role, TargetType: read.TargetType, TargetID: read.TargetID, StartsAt: read.StartsAt, EndsAt: read.EndsAt, RevokedAt: read.RevokedAt}
	if read.EndsWhenField != nil {
		grant.EndsWhenField = *read.EndsWhenField
	}
	if read.EndsWhenState != nil {
		grant.EndsWhenState = *read.EndsWhenState
	}
	return grant, nil
}

// NewGrant constructs the row to create and the token to return to the
// holder. The generated type checks the row's wire representation.
func NewGrant[T any](input access.IssueGrantInput) (*T, string, error) {
	token, err := access.NewGrantToken()
	if err != nil {
		return nil, "", err
	}
	starts := input.StartsAt
	if starts.IsZero() {
		starts = time.Now()
	}
	members := map[string]any{
		"holder":     input.Holder,
		"holderKind": input.HolderKind,
		"role":       input.Role,
		"targetType": input.TargetType,
		"targetId":   input.TargetID,
		"startsAt":   starts.UTC().Format(time.RFC3339Nano),
		"tokenHash":  access.GrantTokenHash(token),
		"createdAt":  time.Now().UTC().Format(time.RFC3339Nano),
	}
	if input.EndsAt != nil {
		members["endsAt"] = input.EndsAt.UTC().Format(time.RFC3339Nano)
	}
	if input.EndsWhenField != "" {
		members["endsWhenField"] = input.EndsWhenField
		members["endsWhenState"] = input.EndsWhenState
	}
	data, err := json.Marshal(members)
	if err != nil {
		return nil, "", err
	}
	var row T
	if err := json.Unmarshal(data, &row); err != nil {
		return nil, "", fmt.Errorf("orm: issue a grant: %w", err)
	}
	return &row, token, nil
}

// Targets reads a batch of target rows as their wire members, by ID.
type Targets func(targetType string, ids []string) (map[string]map[string]any, error)

// GrantEnded checks time and revocation before reading a conditional target.
func GrantEnded(grant access.Grant, now time.Time, targetsFor Targets) (string, error) {
	if ended := grant.EndedByDate(now); ended != "" {
		return ended, nil
	}
	if grant.EndsWhenField == "" {
		return "", nil
	}
	targets, err := targetsFor(grant.TargetType, []string{grant.TargetID})
	if err != nil {
		return "", err
	}
	return grantEndedByTarget(grant, targets), nil
}

// grantEndedByTarget is why grant, which ends on its target's state, is
// not active, given its target type's rows by id: its target is gone, or
// its field holds the state that ends it; "" when neither.
func grantEndedByTarget(grant access.Grant, targets map[string]map[string]any) string {
	members, found := targets[grant.TargetID]
	switch {
	case !found:
		return access.GrantTargetGone
	case grantMemberText(members[grant.EndsWhenField]) == grant.EndsWhenState:
		return access.GrantEndedState
	}
	return ""
}

// grantMemberText is a target row's member as a grant's end state
// compares it: "" for none.
func grantMemberText(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	}
	return fmt.Sprint(value)
}

// GrantTargetKeys returns ids as keys, each once, and the ids by each key's
// wire form; an id that is no key is left out.
func GrantTargetKeys[T any](ids []string, parse func(string) (T, error)) ([]T, map[string][]string) {
	var keys []T
	named := map[string][]string{}
	for _, id := range ids {
		key, err := parse(id)
		if err != nil {
			continue
		}
		wire, err := json.Marshal(key)
		if err != nil {
			continue
		}
		if _, seen := named[string(wire)]; !seen {
			keys = append(keys, key)
		}
		named[string(wire)] = append(named[string(wire)], id)
	}
	return keys, named
}

// GrantTargetMembers returns the target rows as their
// members under each id named holds for the key.
func GrantTargetMembers[T any](rows []T, named map[string][]string, key func(T) any) (map[string]map[string]any, error) {
	wires := make([]string, len(rows))
	for i, row := range rows {
		wire, err := json.Marshal(key(row))
		if err != nil {
			return nil, err
		}
		wires[i] = string(wire)
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	var members []map[string]any
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]any, len(members))
	for i, row := range members {
		for _, id := range named[wires[i]] {
			out[id] = row
		}
	}
	return out, nil
}

// ActiveGrants drops expired grants, batching all conditional grants by
// target type and retaining the original order of active grants.
func ActiveGrants[T any](rows []T, now time.Time, targetsFor Targets) ([]access.Grant, error) {
	var current []access.Grant
	ending := map[string][]string{}
	for _, row := range rows {
		grant, err := GrantOf(row)
		if err != nil {
			return nil, err
		}
		if grant.EndedByDate(now) != "" {
			continue
		}
		current = append(current, grant)
		if grant.EndsWhenField != "" {
			ending[grant.TargetType] = append(ending[grant.TargetType], grant.TargetID)
		}
	}
	targets := make(map[string]map[string]map[string]any, len(ending))
	for targetType, ids := range ending {
		read, err := targetsFor(targetType, ids)
		if err != nil {
			return nil, err
		}
		targets[targetType] = read
	}
	var active []access.Grant
	for _, grant := range current {
		if grant.EndsWhenField != "" && grantEndedByTarget(grant, targets[grant.TargetType]) != "" {
			continue
		}
		active = append(active, grant)
	}
	return active, nil
}

// refused keeps the generated API's exact diagnostic text and sentinel.
func refused(reason string) error {
	return fmt.Errorf("%s: %w", reason, access.ErrGrantRefused)
}

// AuthenticateGrant verifies the grant before looking up permissions and
// role paths. A missing role grants no permissions or additional paths.
func AuthenticateGrant(grant access.Grant, now time.Time, targetsFor Targets, role func(string) ([]string, []string, error)) (access.GrantAuthentication, error) {
	if grant.TargetType == "CalendarFeed" || strings.HasPrefix(grant.TargetType, "CalendarFeed;") {
		return access.GrantAuthentication{}, refused("A calendar feed's token reads its feed alone")
	}
	ended, err := GrantEnded(grant, now, targetsFor)
	if err != nil {
		return access.GrantAuthentication{}, err
	}
	if ended == access.GrantNotStarted {
		return access.GrantAuthentication{}, refused("The grant has not started")
	}
	if ended != "" {
		return access.GrantAuthentication{}, refused("The grant has ended")
	}
	permissions, reaches, err := role(grant.Role)
	if err != nil {
		return access.GrantAuthentication{}, err
	}
	if permissions == nil {
		permissions = []string{}
	}
	return access.GrantAuthentication{
		Principal: access.Principal{
			Subject:    grant.Holder,
			Kind:       grant.HolderPrincipalKind(),
			Grants:     []access.GrantReach{{ID: grant.ID, TargetType: grant.TargetType, TargetID: grant.TargetID, Reaches: access.ReachesOf(reaches)}},
			Credential: &access.Credential{Kind: access.CredentialGrant, ID: grant.ID},
		},
		Role:        grant.Role,
		Permissions: permissions,
	}, nil
}

// LogRow decodes the log entry with the generated type's wire checks.
func LogRow[T any](entry access.LogEntry) (*T, error) {
	members := map[string]any{"at": time.Now().UTC().Format(time.RFC3339Nano), "kind": entry.Kind}
	for name, value := range map[string]string{
		"principal":     entry.Principal,
		"principalKind": entry.PrincipalKind,
		"actingFor":     entry.ActingFor,
		"credential":    entry.Credential,
		"operation":     entry.Operation,
		"targetType":    entry.TargetType,
		"targetId":      entry.TargetID,
		"field":         entry.Field,
	} {
		if value != "" {
			members[name] = value
		}
	}
	data, err := json.Marshal(members)
	if err != nil {
		return nil, err
	}
	var row T
	if err := json.Unmarshal(data, &row); err != nil {
		return nil, fmt.Errorf("orm: record access: %w", err)
	}
	return &row, nil
}
