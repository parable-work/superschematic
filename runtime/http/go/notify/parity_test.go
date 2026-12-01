package notify

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// parityPath is the notifier's vectors, which the TypeScript runtime's
// notify-parity.test.ts writes (NOTIFY_PARITY_WRITE=1) and the Rust
// runtime's orm::notify reads too.
const parityPath = "../../testdata/notify_parity.json"

type parityVectors struct {
	Addresses []struct {
		Kind, Address, Want string
	} `json:"addresses"`
	Replies []struct {
		Text string `json:"text"`
		Want struct {
			Verb      string   `json:"verb"`
			Reference *int64   `json:"reference"`
			Args      []string `json:"args"`
			Ack       bool     `json:"ack"`
			Undo      bool     `json:"undo"`
			Code      bool     `json:"code"`
		} `json:"want"`
	} `json:"replies"`
	ReferenceInText []struct {
		Text string `json:"text"`
		Want *int64 `json:"want"`
	} `json:"referenceInText"`
	QuietHours []struct {
		At    string  `json:"at"`
		Zone  string  `json:"zone"`
		Wall  string  `json:"wall"`
		Start *string `json:"start"`
		End   *string `json:"end"`
		Want  int     `json:"want"`
	} `json:"quietHours"`
	QuietHoursAcrossChanges []struct {
		At    string `json:"at"`
		Zone  string `json:"zone"`
		Start string `json:"start"`
		End   string `json:"end"`
		Want  int    `json:"want"`
	} `json:"quietHoursAcrossChanges"`
	Trust []struct {
		Held     []string `json:"held"`
		Cap      []string `json:"cap"`
		Need     string   `json:"need"`
		Allows   bool     `json:"allows"`
		Narrowed []string `json:"narrowed"`
	} `json:"trust"`
	CodeHashes []struct{ Code, Want string } `json:"codeHashes"`
	SameIDs    []struct{ ID, Want string }   `json:"sameIds"`
	Paths      struct {
		Tables map[string]struct {
			Key       string `json:"key"`
			Relations []struct {
				Field  string `json:"field"`
				Column string `json:"column"`
				Target string `json:"target"`
			} `json:"relations"`
		} `json:"tables"`
		Rows  map[string]map[string]map[string]any `json:"rows"`
		Cases []struct {
			Table string   `json:"table"`
			Key   string   `json:"key"`
			Path  string   `json:"path"`
			Want  []string `json:"want"`
		} `json:"cases"`
	} `json:"paths"`
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// TestNotifyParityVectors: the Go notifier's pure parts answer the vectors
// the TypeScript runtime wrote, as the Rust runtime's do (D190, D191).
func TestNotifyParityVectors(t *testing.T) {
	data, err := os.ReadFile(parityPath)
	if err != nil {
		t.Fatal(err)
	}
	var vectors parityVectors
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Addresses) == 0 || len(vectors.Replies) == 0 || len(vectors.ReferenceInText) == 0 || len(vectors.QuietHours) == 0 || len(vectors.QuietHoursAcrossChanges) == 0 || len(vectors.Trust) == 0 || len(vectors.CodeHashes) == 0 || len(vectors.SameIDs) == 0 || len(vectors.Paths.Cases) == 0 {
		t.Fatal("the vectors are missing a section")
	}
	for _, c := range vectors.Addresses {
		if got := NormaliseAddress(c.Kind, c.Address); got != c.Want {
			t.Errorf("address %s %q: %q, want %q", c.Kind, c.Address, got, c.Want)
		}
	}
	for _, c := range vectors.Replies {
		read := ReadReplyText(c.Text)
		var reference *int64
		if read.HasReference {
			reference = &read.Reference
		}
		if read.Verb != c.Want.Verb || (reference == nil) != (c.Want.Reference == nil) || (reference != nil && *reference != *c.Want.Reference) || !slices.Equal(read.Args, c.Want.Args) || read.Acknowledges() != c.Want.Ack || read.Undoes() != c.Want.Undo || LooksLikeCode(c.Text) != c.Want.Code {
			t.Errorf("reply %q: %+v (code %v), want %+v", c.Text, read, LooksLikeCode(c.Text), c.Want)
		}
	}
	for _, c := range vectors.ReferenceInText {
		got, ok := ReferenceInText(c.Text)
		if (c.Want == nil) != !ok || (ok && got != *c.Want) {
			t.Errorf("referenceInText %q: (%d, %v), want %v", c.Text, got, ok, c.Want)
		}
	}
	for _, c := range vectors.QuietHours {
		parts := strings.Split(c.Wall, ":")
		hour, _ := strconv.Atoi(parts[0])
		minute, _ := strconv.Atoi(parts[1])
		second, _ := strconv.Atoi(parts[2])
		if got := QuietDelaySeconds(hour*60+minute, second, text(c.Start), text(c.End)); got != c.Want {
			t.Errorf("quiet hours at %s in [%s, %s): %d, want %d", c.Wall, text(c.Start), text(c.End), got, c.Want)
		}
		at, err := time.Parse(time.RFC3339, c.At)
		if err != nil {
			t.Fatal(err)
		}
		loc, err := time.LoadLocation(c.Zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := QuietDelayAt(at, loc, text(c.Start), text(c.End)); got != c.Want {
			t.Errorf("quiet hours at %s in %s, [%s, %s): %d, want %d", c.At, c.Zone, text(c.Start), text(c.End), got, c.Want)
		}
	}
	// The nights the clocks change inside the window (#602): the window's
	// instants in the zone, which the wall time alone does not give.
	for _, c := range vectors.QuietHoursAcrossChanges {
		at, err := time.Parse(time.RFC3339, c.At)
		if err != nil {
			t.Fatal(err)
		}
		loc, err := time.LoadLocation(c.Zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := QuietDelayAt(at, loc, c.Start, c.End); got != c.Want {
			t.Errorf("quiet hours at %s in %s, [%s, %s): %d, want %d", c.At, c.Zone, c.Start, c.End, got, c.Want)
		}
	}
	for _, c := range vectors.Trust {
		if got := ReplyAllows(c.Held, c.Cap, c.Need); got != c.Allows {
			t.Errorf("trust %v within %v of %s: %v, want %v", c.Held, c.Cap, c.Need, got, c.Allows)
		}
		if got := NarrowedPermissions(c.Held, c.Cap); !slices.Equal(got, c.Narrowed) {
			t.Errorf("trust %v narrowed to %v: %v, want %v", c.Held, c.Cap, got, c.Narrowed)
		}
	}
	for _, c := range vectors.CodeHashes {
		if got := CodeHash(c.Code); got != c.Want {
			t.Errorf("code %q: %s, want %s", c.Code, got, c.Want)
		}
	}
	for _, c := range vectors.SameIDs {
		if got := SameID(c.ID); got != c.Want {
			t.Errorf("id %q: %s, want %s", c.ID, got, c.Want)
		}
	}
	tables := make(map[string]notifications.Table, len(vectors.Paths.Tables))
	for name, tdef := range vectors.Paths.Tables {
		rels := make(map[string]notifications.Relation, len(tdef.Relations))
		for _, rel := range tdef.Relations {
			rels[rel.Field] = notifications.Relation{Target: rel.Target, Member: rel.Field}
		}
		tables[name] = notifications.Table{Key: tdef.Key, Relations: rels}
	}
	for _, c := range vectors.Paths.Cases {
		if got := ResolveRecipientPath(tables, vectors.Paths.Rows, c.Table, c.Key, c.Path); !slices.Equal(got, c.Want) {
			t.Errorf("path %s/%s %q: %v, want %v", c.Table, c.Key, c.Path, got, c.Want)
		}
	}
}
