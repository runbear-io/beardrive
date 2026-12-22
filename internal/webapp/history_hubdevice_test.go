package webapp

import "testing"

// The hub's own device is flagged in history so the UI can leave its name
// ("webhost") out of "whose version is this" (UX round 2, PR #477).
func TestMarkHubDevice(t *testing.T) {
	s := &Server{Device: Identity{ID: "hubdev", Name: "webhost"}}
	es := []HistoryEntry{{Device: historyDevice{ID: "hubdev", Name: "webhost"}}, {Device: historyDevice{ID: "mac1", Name: "Ana's Mac"}}}
	s.markHubDevice(es)
	if !es[0].Device.Hub || es[1].Device.Hub {
		t.Fatalf("hub flags = %v, %v; want true, false", es[0].Device.Hub, es[1].Device.Hub)
	}
	(&Server{}).markHubDevice(es[1:]) // no hub identity: nothing is flagged
	if es[1].Device.Hub {
		t.Fatal("an empty hub device id flagged a real device")
	}
}
