package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestServeConfigCollabHistory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	for _, limit := range []int{-1, 0, 1, 8<<20 - 1, 8 << 20, 128 << 20} {
		body := fmt.Sprintf(`{"collab":{"legacy_history":true,"history_read_limit":%d}}`, limit)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadWebConfig(file)
		if limit != 0 && limit < 8<<20 {
			if err == nil {
				t.Fatalf("accepted history read limit %d", limit)
			}
			continue
		}
		if err != nil || cfg.Collab == nil || !cfg.Collab.LegacyHistory || cfg.Collab.HistoryReadLimit != limit {
			t.Fatalf("limit %d: %+v, %v", limit, cfg.Collab, err)
		}
	}
}
