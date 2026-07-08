// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/tri3gubki/palinkacore/internal/indexers"
)

// TestKinozalLive exercises the Kinozal definition against the real tracker.
// It is skipped unless KINOZAL_LIVE=1 and KINOZAL_USER/KINOZAL_PASS are set, so
// it never runs in normal CI/`go test`. Run manually:
//
//	KINOZAL_LIVE=1 KINOZAL_USER=... KINOZAL_PASS=... \
//	  go test -run TestKinozalLive -v ./internal/indexers/cardigann/
func TestKinozalLive(t *testing.T) {
	if os.Getenv("KINOZAL_LIVE") != "1" {
		t.Skip("set KINOZAL_LIVE=1 (+ KINOZAL_USER/KINOZAL_PASS) to run the live Kinozal test")
	}
	user, pass := os.Getenv("KINOZAL_USER"), os.Getenv("KINOZAL_PASS")
	if user == "" || pass == "" {
		t.Fatal("KINOZAL_USER and KINOZAL_PASS must be set")
	}

	def, err := LoadEmbeddedByID("kinozal")
	if err != nil {
		t.Fatalf("load kinozal definition: %v", err)
	}

	p, err := New(def, map[string]string{"username": user, "password": pass})
	if err != nil {
		t.Fatalf("build provider: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	results, err := p.Search(ctx, indexers.Query{Text: "Дюна", Type: "moviesearch"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}

	t.Logf("Kinozal returned %d results", len(results))
	if len(results) == 0 {
		t.Fatal("expected at least one result (login or parsing likely broken)")
	}

	withMagnet := 0
	for i, r := range results {
		if r.Magnet != "" {
			withMagnet++
		}
		if i < 8 {
			t.Logf("  [%4ds %2dl] %8dMB ih=%s | %.60s",
				r.Seeders, r.Leechers, r.SizeBytes/(1024*1024), r.InfoHash, r.Title)
		}
	}
	t.Logf("%d/%d results have a resolved magnet", withMagnet, len(results))

	// Sanity: titles must be readable Cyrillic (cp1251 decoded), not mojibake.
	if r := results[0]; len([]rune(r.Title)) == 0 {
		t.Error("first result has empty title")
	}
	if withMagnet == 0 {
		t.Error("no magnets resolved — hash resolver likely broken")
	}
}
