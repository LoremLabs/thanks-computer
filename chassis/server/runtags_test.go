package server

import "testing"

func TestRunTags(t *testing.T) {
	if got := runTags(`{"_txc":{"rid":"r2","tcp":{"conn":"r1","seq":1}}}`); got["tcp.conn"] != "r1" || len(got) != 1 {
		t.Errorf("tcp run: %v", got)
	}
	for _, raw := range []string{`{"_txc":{"rid":"r1","src":"http"}}`, `{"_txc":{"tcp":{"conn":7}}}`, `{"_txc":{"tcp":{"conn":""}}}`, ``} {
		if got := runTags(raw); got != nil {
			t.Errorf("%s: %v", raw, got)
		}
	}
}
