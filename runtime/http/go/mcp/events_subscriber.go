package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/session"
)

// EventSubscriber is who a webhook subscription is for (#1106), which its
// row's callerSubject holds as JSON: the caller as the endpoint names it
// (CallerOf), which events/unsubscribe matches; the principal's subject
// and kind (user, party, agent); and the permissions its roles gave it
// when it subscribed, an API key's narrowing kept. The bridge delivers an
// occurrence to it only when those permissions, narrowed to the roles a
// user holds now, pass the event's check, and the principal reads the
// occurrence's row (EventBridge).
type EventSubscriber struct {
	Caller      string   `json:"caller"`
	Subject     string   `json:"subject,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	Permissions []string `json:"permissions"`
}

// EventSubscriberOf is the subscriber of ctx, the request that subscribes,
// whose endpoint names it caller.
func EventSubscriberOf(ctx context.Context, caller string) EventSubscriber {
	principal := session.GetCaller(ctx)
	sub := EventSubscriber{Caller: caller, Subject: principal.Subject, Permissions: TaskCallerOf(ctx).Permissions}
	if sub.Subject != "" {
		sub.Kind = string(principal.KindOrUser())
	}
	if sub.Permissions == nil {
		sub.Permissions = []string{}
	}
	return sub
}

// subscriberOf reads a subscription's callerSubject: the JSON of an
// EventSubscriber, or, as a row written before it was, the caller alone,
// with no permissions.
func subscriberOf(recorded string) EventSubscriber {
	var sub EventSubscriber
	if strings.HasPrefix(strings.TrimSpace(recorded), "{") && json.Unmarshal([]byte(recorded), &sub) == nil && sub.Caller != "" {
		return sub
	}
	return EventSubscriber{Caller: recorded, Permissions: []string{}}
}
