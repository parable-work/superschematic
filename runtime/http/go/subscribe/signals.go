package subscribe

import "encoding/json"

// BehaviorSignal is one signal a committed transaction's behaviors sent
// (D77's primitive 2, #697), as a generated ORM's OnBehaviorSignals reports
// it and the TypeScript runtime's BehaviorSignal holds it: the row's table,
// unquoted, and its key as a change notice names it (#1078), a UUID key
// hyphenated, "" for a signal about no row; the use whose behavior declares
// it, its name and its data; and whether it is ephemeral.
type BehaviorSignal struct {
	Table     string
	Key       string
	UseID     string
	Name      string
	Data      json.RawMessage
	Ephemeral bool
}

// localNotifier is a hub that tells its attached publishers, a memory
// store's bridge among them, of what it hears (InProcessHub.NotifyLocal).
type localNotifier interface {
	NotifyLocal(notice Notice)
}

// PublishBehaviorSignals hands committed behavior signals to hub (#1169), as
// the TypeScript runtime's behaviorSignalHook does: each one about a row is
// a notice on its table and key carrying the signal, which wakes the
// streams open on the row and, through hub's memory-store bridge, the other
// replicas' (#696). A signal about no row reaches no stream. Call it only
// once the transaction that sent them has committed, as the ORM's
// OnBehaviorSignals does.
func PublishBehaviorSignals(hub Hub, signals []BehaviorSignal) {
	if hub == nil {
		return
	}
	for _, sig := range signals {
		if sig.Key == "" {
			continue
		}
		data := sig.Data
		if len(data) == 0 {
			data = json.RawMessage("null")
		}
		notice := Notice{
			Table:  sig.Table,
			Key:    sig.Key,
			Signal: &Signal{UseID: sig.UseID, Name: sig.Name, Data: data, Ephemeral: sig.Ephemeral},
		}
		if local, ok := hub.(localNotifier); ok {
			local.NotifyLocal(notice)
		} else {
			hub.Notify(notice)
		}
	}
}
