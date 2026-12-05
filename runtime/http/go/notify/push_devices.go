package notify

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// Defaults for blind mobile push wake delivery (#932).
const (
	DefaultPushDeviceCap        = 20
	DefaultPushDeviceFailureCap = 5
	DefaultNotificationsPath    = "/api/notifications"
)

var validPushPlatforms = []providers.PushPlatform{
	providers.PushPlatformAPNs,
	providers.PushPlatformFCM,
	providers.PushPlatformWebPush,
}

// RegisterPushDeviceInput is what RegisterPushDevice takes (#932).
type RegisterPushDeviceInput struct {
	Platform       providers.PushPlatform `json:"platform"`
	DeviceToken    string                 `json:"deviceToken"`
	WakeCapability string                 `json:"wakeCapability,omitempty"`
	KeyAttestation map[string]any         `json:"keyAttestation,omitempty"`
	Session        string                 `json:"-"`
}

// PushDeviceRegistration is what RegisterPushDevice returns (#932).
// Never exposes the device token or hashes.
type PushDeviceRegistration struct {
	ID             string                 `json:"id"`
	Platform       providers.PushPlatform `json:"platform"`
	WakeCapability string                 `json:"wakeCapability,omitempty"`
	LastSeenAt     time.Time              `json:"lastSeenAt"`
	CreatedAt      time.Time              `json:"createdAt"`
}

// PullInboxSinceOptions are what PullInboxSince takes (#932).
type PullInboxSinceOptions struct {
	Cursor    string
	Limit     int
	Principal *access.Principal
}

// PullInboxSinceResult is what PullInboxSince returns (#932).
type PullInboxSinceResult struct {
	Notices []Notice
	Cursor  string
	HasMore bool
}

// HasPushDevices reports whether the database declares @notifier("pushDevices") (#932).
func (n *Notifier) HasPushDevices() bool {
	return n.pushDevices != nil
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomWakeCapability() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func isWakeChannel(adapter providers.ChannelAdapter) bool {
	return providers.DeliveryModeOf(adapter) == providers.DeliveryModeWake
}

func (n *Notifier) validateWakeChannelTrust(ctx context.Context, c channel) error {
	if !isWakeChannel(c.adapter) {
		return nil
	}
	if _, ok := c.adapter.(providers.ChannelInboundReader); ok {
		return refused("wake channel %q cannot implement inbound replies (#932)", c.kind)
	}
	if n.trust == nil {
		return nil
	}
	found, err := n.findOne(ctx, n.host, n.trust.where().eq("channelKind", c.kind), "")
	if err != nil {
		return err
	}
	if found != nil {
		return refused("wake channel %q cannot be listed as a reply-capable channel in ChannelTrust (#932)", c.kind)
	}
	return nil
}

func (n *Notifier) hasWakeChannelOfKind(ctx context.Context, kind string) (bool, error) {
	all, err := n.channels(ctx)
	if err != nil {
		return false, err
	}
	for _, c := range all {
		if c.kind == kind && isWakeChannel(c.adapter) {
			return true, nil
		}
	}
	return false, nil
}

func (n *Notifier) pushDevicesTable() (table, error) {
	if n.pushDevices == nil {
		return table{}, refused(`the database declares no @notifier("pushDevices") table`)
	}
	return *n.pushDevices, nil
}

func (n *Notifier) pushDeviceCap() int {
	if n.opts.PushDeviceCap > 0 {
		return n.opts.PushDeviceCap
	}
	return DefaultPushDeviceCap
}

func (n *Notifier) pushDeviceFailureCap() int64 {
	if n.opts.PushDeviceFailureCap > 0 {
		return int64(n.opts.PushDeviceFailureCap)
	}
	return DefaultPushDeviceFailureCap
}

// deviceTokenOf opens the device's token through its repository as system so
// Encrypted<string> tokens are decrypted when outputs.sql.encryption is set,
// falling back to the raw column value when no repository record is present.
func (n *Notifier) deviceTokenOf(ctx context.Context, h notifications.Host, t table, device row) string {
	id := device.str("id")
	if id != "" {
		if rec, ok, err := h.Record(n.system(ctx), t.Type, id); err == nil && ok {
			if tok, ok := rec["deviceToken"].(string); ok && tok != "" {
				return tok
			}
		}
	}
	return device.str("deviceToken")
}

// sealDeviceToken writes token through the table's repository so
// Encrypted<string> seals it at rest when outputs.sql.encryption is set,
// falling back to a direct SQL update when the host has no repository.
func (n *Notifier) sealDeviceToken(ctx context.Context, h notifications.Host, t table, id, token string) error {
	payload, err := json.Marshal(map[string]any{"deviceToken": token})
	if err != nil {
		return err
	}
	if err := h.Update(n.system(ctx), t.Type, id, payload); err == nil {
		return nil
	}
	return n.update(ctx, h, t, id, map[string]any{"deviceToken": token})
}

// deliverWake delivers a notice over a blind wake channel (#932).
func (n *Notifier) deliverWake(ctx context.Context, id string, delivery row, notice *Notice, recipient RecipientRef, c channel) error {
	sender, ok := c.adapter.(providers.ChannelWakeSender)
	if !ok {
		delivery["slot"] = c.slot
		return n.fallThroughAlone(ctx, delivery, fmt.Sprintf("wake channel %s implements no SendWake", c.kind))
	}
	if n.pushDevices == nil {
		delivery["slot"] = c.slot
		return n.fallThroughAlone(ctx, delivery, `the database declares no @notifier("pushDevices") table`)
	}
	if recipient.ID == "" {
		delivery["slot"] = c.slot
		return n.fallThroughAlone(ctx, delivery, "wake delivery requires a recipient")
	}
	// Re-check quiet hours for non-urgent notices so fallthroughs and retries
	// never wake a device during quiet hours while urgent wakes always pass.
	if notice != nil && notice.Urgency != "urgent" {
		pref, err := n.preferenceOf(ctx, n.host, recipient, notice.EventKind, notice.Urgency)
		if err != nil {
			return err
		}
		if delay, err := quietDelay(n.now(), pref.timeZone, pref.quietStart, pref.quietEnd); err == nil && delay > 0 {
			d := time.Duration(delay) * time.Second
			return n.host.Transaction(ctx, func(h notifications.Host) error {
				if err := n.update(ctx, h, n.deliveries, id, map[string]any{"dueAt": n.now().Add(d)}); err != nil {
					return err
				}
				return h.Enqueue(ctx, notifications.Work{Step: "deliver", Delivery: id}, d)
			})
		}
	}
	t := *n.pushDevices
	if !t.holds("principal", recipient.ID) {
		delivery["slot"] = c.slot
		return n.fallThroughAlone(ctx, delivery, "the recipient has no active push devices")
	}
	devices, err := n.find(ctx, n.host, t.where().eq("principal", recipient.ID).null("revokedAt"), t.c("lastSeenAt")+" DESC", n.pushDeviceCap())
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		delivery["slot"] = c.slot
		return n.fallThroughAlone(ctx, delivery, "the recipient has no active push devices")
	}
	priority := providers.WakePriorityNormal
	if notice != nil && notice.Urgency == "urgent" {
		priority = providers.WakePriorityUrgent
	}
	var badge *int
	if !n.opts.ZeroMetadataWake && n.inbox.holds("recipient", recipient.ID) {
		unread, err := n.find(ctx, n.host, n.inbox.where().eq("recipient", recipient.ID).eq("state", "unread"), "", 1000)
		if err != nil {
			return err
		}
		count := len(unread)
		badge = &count
	}
	succeeded := 0
	firstMsgID := ""
	firstState := "sent"
	lastDetail := "all push device wakes failed"
	failureCap := n.pushDeviceFailureCap()
	for _, device := range devices {
		devID := device.str("id")
		handle := n.deviceTokenOf(ctx, n.host, t, device)
		if handle == "" {
			lastDetail = "push device has no token"
			continue
		}
		// Structurally zero-plaintext OutboundWake (#932).
		wake := providers.OutboundWake{
			DeviceHandle:   handle,
			Platform:       providers.PushPlatform(device.str("platform")),
			WakeID:         uuid.NewString(),
			Priority:       priority,
			Badge:          badge,
			IdempotencyKey: id + ":" + devID,
		}
		res, sendErr := sender.SendWake(ctx, wake)
		if sendErr != nil {
			lastDetail = sendErr.Error()
			n.log.Warn("sendWake failed", zap.String("slot", c.slot), zap.String("delivery", id), zap.String("device", devID), zap.String("detail", lastDetail))
			failures := device.int("failedDeliveries") + 1
			upd := map[string]any{"failedDeliveries": failures}
			if failures >= failureCap {
				upd["revokedAt"] = n.now()
				upd["revokedReason"] = "failures"
			}
			if err := n.update(ctx, n.host, t, devID, upd); err != nil {
				return err
			}
			continue
		}
		if res.TokenInvalid {
			lastDetail = "push device token invalid"
			if err := n.update(ctx, n.host, t, devID, map[string]any{"revokedAt": n.now(), "revokedReason": "tokenInvalid"}); err != nil {
				return err
			}
			continue
		}
		if res.State == providers.DeliveryFailed {
			lastDetail = "push service reported failure"
			failures := device.int("failedDeliveries") + 1
			upd := map[string]any{"failedDeliveries": failures}
			if failures >= failureCap {
				upd["revokedAt"] = n.now()
				upd["revokedReason"] = "failures"
			}
			if err := n.update(ctx, n.host, t, devID, upd); err != nil {
				return err
			}
			continue
		}
		if device.int("failedDeliveries") > 0 {
			if err := n.update(ctx, n.host, t, devID, map[string]any{"failedDeliveries": 0}); err != nil {
				return err
			}
		}
		succeeded++
		if succeeded == 1 {
			firstMsgID = res.ProviderMessageID
			firstState = sentState(res.State)
		}
	}
	if succeeded == 0 {
		delivery["slot"] = c.slot
		return n.fallThroughAlone(ctx, delivery, lastDetail)
	}
	at := n.now()
	values := map[string]any{"state": firstState, "slot": c.slot, "providerMessageId": nullable(firstMsgID), "sentAt": at}
	if firstState == "delivered" {
		values["deliveredAt"] = at
	}
	if err := n.update(ctx, n.host, n.deliveries, id, values); err != nil {
		return err
	}
	_, reports := c.adapter.(providers.ChannelStatusReader)
	switch {
	case reports && firstState != "delivered" && firstState != "read":
		return n.host.Enqueue(ctx, notifications.Work{Step: "timeout", Delivery: id}, n.timeout)
	case !reports:
		return n.update(ctx, n.host, n.deliveries, id, map[string]any{"endedAt": n.now()})
	}
	return nil
}

// RegisterPushDevice registers or rotates a push device for recipient (#932).
func (n *Notifier) RegisterPushDevice(ctx context.Context, recipient RecipientRef, input RegisterPushDeviceInput) (PushDeviceRegistration, error) {
	t, err := n.pushDevicesTable()
	if err != nil {
		return PushDeviceRegistration{}, err
	}
	if !slices.Contains(validPushPlatforms, input.Platform) {
		return PushDeviceRegistration{}, refused("platform must be one of apns, fcm, webpush; got %q", input.Platform)
	}
	token := strings.TrimSpace(input.DeviceToken)
	if token == "" {
		return PushDeviceRegistration{}, refused("deviceToken is required")
	}
	tokenHash := sha256HexString(token)
	at := n.now()
	var reg PushDeviceRegistration
	err = n.host.Transaction(ctx, func(h notifications.Host) error {
		// 1. Rotate an existing device in place when its wakeCapability is presented.
		if capToken := strings.TrimSpace(input.WakeCapability); capToken != "" {
			capHash := sha256HexString(capToken)
			existing, err := n.findOne(ctx, h, t.where().eq("principal", recipient.ID).eq("wakeCapabilityHash", capHash).null("revokedAt"), "")
			if err != nil {
				return err
			}
			if existing != nil {
				existingID := existing.str("id")
				clash, err := n.find(ctx, h, t.where().eq("deviceTokenHash", tokenHash).null("revokedAt"), "", 20)
				if err != nil {
					return err
				}
				for _, r := range clash {
					if SameID(r.str("id")) != SameID(existingID) {
						if err := n.update(ctx, h, t, r.str("id"), map[string]any{"revokedAt": at, "revokedReason": "reassigned"}); err != nil {
							return err
						}
					}
				}
				upd := map[string]any{
					"platform":         string(input.Platform),
					"deviceTokenHash":  tokenHash,
					"lastSeenAt":       at,
					"failedDeliveries": 0,
				}
				if input.KeyAttestation != nil {
					upd["keyAttestation"] = input.KeyAttestation
				}
				if input.Session != "" {
					upd["session"] = input.Session
				}
				if err := n.update(ctx, h, t, existingID, upd); err != nil {
					return err
				}
				if err := n.sealDeviceToken(ctx, h, t, existingID, token); err != nil {
					return err
				}
				createdAt := at
				if ts := existing.time("createdAt"); ts != nil {
					createdAt = *ts
				}
				reg = PushDeviceRegistration{
					ID:         existingID,
					Platform:   input.Platform,
					LastSeenAt: at,
					CreatedAt:  createdAt,
				}
				return nil
			}
		}
		// 2. Check if this device token is already registered and active.
		matching, err := n.find(ctx, h, t.where().eq("deviceTokenHash", tokenHash).null("revokedAt"), "", 20)
		if err != nil {
			return err
		}
		var ownExisting row
		for _, r := range matching {
			if SameID(r.str("principal")) == SameID(recipient.ID) && ownExisting == nil {
				ownExisting = r
			} else {
				if err := n.update(ctx, h, t, r.str("id"), map[string]any{"revokedAt": at, "revokedReason": "reassigned"}); err != nil {
					return err
				}
			}
		}
		if ownExisting != nil {
			existingID := ownExisting.str("id")
			upd := map[string]any{
				"platform":         string(input.Platform),
				"lastSeenAt":       at,
				"failedDeliveries": 0,
			}
			if input.KeyAttestation != nil {
				upd["keyAttestation"] = input.KeyAttestation
			}
			if input.Session != "" {
				upd["session"] = input.Session
			}
			if err := n.update(ctx, h, t, existingID, upd); err != nil {
				return err
			}
			if err := n.sealDeviceToken(ctx, h, t, existingID, token); err != nil {
				return err
			}
			createdAt := at
			if ts := ownExisting.time("createdAt"); ts != nil {
				createdAt = *ts
			}
			reg = PushDeviceRegistration{
				ID:         existingID,
				Platform:   input.Platform,
				LastSeenAt: at,
				CreatedAt:  createdAt,
			}
			return nil
		}
		// 3. Register a new device with a fresh opaque wake capability returned once.
		wakeCap, err := randomWakeCapability()
		if err != nil {
			return err
		}
		values := map[string]any{
			"principal":          recipient.ID,
			"platform":           string(input.Platform),
			"deviceTokenHash":    tokenHash,
			"wakeCapabilityHash": sha256HexString(wakeCap),
			"keyAttestation":     input.KeyAttestation,
			"session":            nullable(input.Session),
			"lastSeenAt":         at,
			"failedDeliveries":   0,
			"createdAt":          at,
		}
		created, err := n.insert(ctx, h, t, values)
		if err != nil {
			return err
		}
		createdID := created.str("id")
		if err := n.sealDeviceToken(ctx, h, t, createdID, token); err != nil {
			return err
		}
		// 4. Enforce per-principal active device cap by LRU-evicting oldest unseen devices.
		capLimit := n.pushDeviceCap()
		active, err := n.find(ctx, h, t.where().eq("principal", recipient.ID).null("revokedAt"), t.c("lastSeenAt")+" DESC, "+t.c("createdAt")+" DESC", capLimit+50)
		if err != nil {
			return err
		}
		if len(active) > capLimit {
			for _, excess := range active[capLimit:] {
				if SameID(excess.str("id")) == SameID(createdID) {
					continue
				}
				if err := n.update(ctx, h, t, excess.str("id"), map[string]any{"revokedAt": at, "revokedReason": "evicted"}); err != nil {
					return err
				}
			}
		}
		reg = PushDeviceRegistration{
			ID:             createdID,
			Platform:       input.Platform,
			WakeCapability: wakeCap,
			LastSeenAt:     at,
			CreatedAt:      at,
		}
		return nil
	})
	return reg, err
}

// RevokePushDevice revokes one push device owned by recipient (#932).
func (n *Notifier) RevokePushDevice(ctx context.Context, recipient RecipientRef, id, reason string) error {
	t, err := n.pushDevicesTable()
	if err != nil {
		return err
	}
	if reason == "" {
		reason = "user"
	}
	found, err := n.byID(ctx, n.host, t, id)
	if err != nil {
		return err
	}
	if found == nil || SameID(found.str("principal")) != SameID(recipient.ID) {
		return refused("no such push device of the caller")
	}
	if found.isNull("revokedAt") {
		return n.update(ctx, n.host, t, found.str("id"), map[string]any{"revokedAt": n.now(), "revokedReason": reason})
	}
	return nil
}

// RevokeSessionPushDevices revokes all active push devices bound to sessionID (#932).
func (n *Notifier) RevokeSessionPushDevices(ctx context.Context, sessionID string) (int, error) {
	if n.pushDevices == nil || sessionID == "" {
		return 0, nil
	}
	t := *n.pushDevices
	active, err := n.find(ctx, n.host, t.where().eq("session", sessionID).null("revokedAt"), "", 1000)
	if err != nil {
		return 0, err
	}
	if len(active) == 0 {
		return 0, nil
	}
	at := n.now()
	for _, r := range active {
		if err := n.update(ctx, n.host, t, r.str("id"), map[string]any{"revokedAt": at, "revokedReason": "signout"}); err != nil {
			return 0, err
		}
	}
	return len(active), nil
}

// RevokePrincipalPushDevices revokes all active push devices of principalID,
// keeping those bound to keepSessionID when non-empty (#932).
func (n *Notifier) RevokePrincipalPushDevices(ctx context.Context, principalID, keepSessionID string) (int, error) {
	if n.pushDevices == nil || principalID == "" {
		return 0, nil
	}
	t := *n.pushDevices
	if !t.holds("principal", principalID) {
		return 0, nil
	}
	active, err := n.find(ctx, n.host, t.where().eq("principal", principalID).null("revokedAt"), "", 1000)
	if err != nil {
		return 0, err
	}
	at := n.now()
	revoked := 0
	for _, r := range active {
		if keepSessionID != "" && r.str("session") == keepSessionID {
			continue
		}
		if err := n.update(ctx, n.host, t, r.str("id"), map[string]any{"revokedAt": at, "revokedReason": "signout"}); err != nil {
			return revoked, err
		}
		revoked++
	}
	return revoked, nil
}

// PullInboxSince returns recipient's notices strictly after opts.Cursor,
// re-verifying underlying record visibility as the authenticated caller at
// read time (#932). Notices whose target row is no longer readable are omitted.
func (n *Notifier) PullInboxSince(ctx context.Context, recipient RecipientRef, opts PullInboxSinceOptions) (PullInboxSinceResult, error) {
	var cursorRef int64
	if raw := strings.TrimSpace(opts.Cursor); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			return PullInboxSinceResult{}, refused("cursor must be a non-negative integer; got %q", raw)
		}
		cursorRef = parsed
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if !n.inbox.holds("recipient", recipient.ID) {
		return PullInboxSinceResult{Notices: []Notice{}, Cursor: strconv.FormatInt(cursorRef, 10)}, nil
	}
	var principal access.Principal
	if opts.Principal != nil {
		principal = *opts.Principal
	} else {
		var err error
		principal, err = n.readerOf(ctx, n.host, recipient)
		if err != nil {
			return PullInboxSinceResult{}, err
		}
	}
	notices := make([]Notice, 0)
	lastRef := cursorRef
	hasMore := false
	batchSize := max(limit*2, 50)
	if batchSize > 200 {
		batchSize = 200
	}
	for len(notices) < limit {
		batch, err := n.find(ctx, n.host, n.inbox.where().eq("recipient", recipient.ID).cmp("reference", ">", lastRef), n.inbox.c("reference")+" ASC", batchSize)
		if err != nil {
			return PullInboxSinceResult{}, err
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			candidate := noticeOf(r)
			if candidate.SubjectTable != "" && candidate.SubjectKey != "" {
				if !n.readsAs(ctx, n.host, principal, candidate.SubjectTable, candidate.SubjectKey) {
					lastRef = candidate.Reference
					continue
				}
			}
			if len(notices) >= limit {
				hasMore = true
				break
			}
			notices = append(notices, candidate)
			lastRef = candidate.Reference
		}
		if hasMore || len(batch) < batchSize {
			break
		}
	}
	return PullInboxSinceResult{
		Notices: notices,
		Cursor:  strconv.FormatInt(lastRef, 10),
		HasMore: hasMore,
	}, nil
}
