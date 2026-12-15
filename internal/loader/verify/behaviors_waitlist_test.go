package verify_test

import "testing"

// The fixture already links Task.wrap to a Stock table.
func waitlist(doc, task map[string]any) {
	commerce(map[string]any{"unit": map[string]any{"link": "wrap", "quantity": 1}})(doc, task)
	wf := config(task, "Workflow")
	wf["transitions"] = append(wf["transitions"].([]any), map[string]any{"from": "cart", "to": "cancelled"})
	task["behaviors"] = append(task["behaviors"].([]any), map[string]any{"name": "Waitlist", "implements": true, "config": map[string]any{
		"claimant": "owner", "offered": "held", "accepted": "placed", "released": "cancelled", "offerPermission": "stock.promote", "offerMs": 60000,
	}})
}

func TestWaitlistRequiresAnExpiringUnitOfStock(t *testing.T) {
	holdAccepted(t, map[string]func(doc, task map[string]any){"one unit": waitlist})
	edit := func(change func(doc, task map[string]any)) func(doc, task map[string]any) {
		return func(doc, task map[string]any) { waitlist(doc, task); change(doc, task) }
	}
	holdRefusals(t, "Waitlist", []refusalCase{
		{"two units", edit(func(_, task map[string]any) {
			config(task, "Holds")["holds"].(map[string]any)["unit"].(map[string]any)["quantity"] = 2
		}), "exactly one unit"},
		{"wrong commit state", edit(func(_, task map[string]any) { config(task, "Holds")["commitOn"] = []any{"held"} }), "commit on accepted"},
		{"cannot release", edit(func(_, task map[string]any) {
			wf := config(task, "Workflow")
			wf["transitions"] = wf["transitions"].([]any)[:3]
		}), `needs a transition from "cart" to "cancelled"`},
		{"cannot expire", edit(func(_, task map[string]any) {
			config(task, "Workflow")["transitions"].([]any)[2].(map[string]any)["permission"] = "owner.cancel"
		}), "automatic expiry"},
		{"extra transitions", edit(func(_, task map[string]any) {
			wf := config(task, "Workflow")
			wf["transitions"] = append(wf["transitions"].([]any), map[string]any{"from": "cart", "to": "placed"})
		}), "only the four waitlist transitions"},
		{"wrong claimant type", edit(func(_, task map[string]any) { config(task, "Waitlist")["claimant"] = "urgent" }), "readable own field"},
		{"claimant is resource", edit(func(_, task map[string]any) { config(task, "Waitlist")["claimant"] = "wrapId" }), "claimant must differ"},
		{"no capacity guarantee", edit(func(doc, _ map[string]any) {
			stock := doc["types"].(map[string]any)["Inventory"].(map[string]any)
			config(stock, "Stock")["backorder"] = true
		}), "disable Stock backorders"},
	})
}
