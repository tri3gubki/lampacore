// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package database

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
	"go.etcd.io/bbolt"
)

func tempfile(t *testing.T) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "bolt-")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return f.Name()
}

func TestBBoltDB(t *testing.T) {
	dbPath := tempfile(t)
	db, err := NewBBoltDB(dbPath)
	require.NoError(t, err)
	defer db.Close()

	t.Run("Torrents", func(t *testing.T) {
		t.Run("Create and Get", func(t *testing.T) {
			torrent := &api.Torrent{
				Hash: metainfo.NewHashFromHex("08ada5a7a6183aae1e09d831df6748d566095a10"),
				Name: "Sintel",
			}

			err := db.CreateTorrent(torrent)
			require.NoError(t, err)

			retrieved, err := db.GetTorrent(torrent.Hash)
			require.NoError(t, err)
			assert.Equal(t, torrent.Name, retrieved.Name)

			// Try to create the same torrent again.
			err = db.CreateTorrent(torrent)
			assert.ErrorIs(t, err, ErrTorrentExists)
		})

		t.Run("Update", func(t *testing.T) {
			torrent, err := db.GetTorrent(metainfo.NewHashFromHex("08ada5a7a6183aae1e09d831df6748d566095a10"))
			require.NoError(t, err)

			newName := "Sintel Updated"
			torrent.Name = newName

			err = db.UpdateTorrent(torrent)
			require.NoError(t, err)

			updated, err := db.GetTorrent(torrent.Hash)
			require.NoError(t, err)
			assert.Equal(t, newName, updated.Name)
		})

		t.Run("Delete", func(t *testing.T) {
			hash := metainfo.NewHashFromHex("08ada5a7a6183aae1e09d831df6748d566095a10")
			err := db.DeleteTorrent(hash)
			require.NoError(t, err)

			_, err = db.GetTorrent(hash)
			assert.ErrorIs(t, err, ErrTorrentNotFound)
		})
	})

	t.Run("Settings", func(t *testing.T) {
		t.Run("Get and Update", func(t *testing.T) {
			settings, err := db.GetSettings()
			require.NoError(t, err)
			assert.NotNil(t, settings)

			newPort := 9091
			settings.HTTPServerPort = &newPort

			err = db.UpdateSettings(settings)
			require.NoError(t, err)

			updated, err := db.GetSettings()
			require.NoError(t, err)
			assert.Equal(t, newPort, *updated.HTTPServerPort)
		})
	})
}

// newTestDB opens a fresh BBoltDB in t.TempDir() and registers cleanup.
func newTestDB(t *testing.T) *BBoltDB {
	t.Helper()
	db, err := NewBBoltDB(tempfile(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestNewBBoltDB_OpenErrors(t *testing.T) {
	t.Run("path is a directory", func(t *testing.T) {
		dir := t.TempDir()
		_, err := NewBBoltDB(dir)
		require.Error(t, err)
	})

	t.Run("lock contention times out", func(t *testing.T) {
		path := tempfile(t)
		first, err := NewBBoltDB(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = first.Close() })

		// Second opener must time out (bbolt holds an exclusive flock).
		_, err = NewBBoltDB(path)
		require.Error(t, err)
	})
}

func TestClose_IsSafeToCallTwice(t *testing.T) {
	db, err := NewBBoltDB(tempfile(t))
	require.NoError(t, err)
	require.NoError(t, db.Close())
	// bbolt's Close is idempotent — calling it again must not panic or error.
	assert.NoError(t, db.Close())
}

func TestGetTorrents_EmptyAndSorted(t *testing.T) {
	db := newTestDB(t)

	t.Run("empty bucket", func(t *testing.T) {
		got, err := db.GetTorrents()
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("sorted by UpdatedAt desc then CreatedAt", func(t *testing.T) {
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		older := &api.Torrent{
			Hash:      metainfo.NewHashFromHex("1111111111111111111111111111111111111111"),
			Name:      "older",
			CreatedAt: utils.Ptr(base),
		}
		newer := &api.Torrent{
			Hash:      metainfo.NewHashFromHex("2222222222222222222222222222222222222222"),
			Name:      "newer",
			CreatedAt: utils.Ptr(base.Add(time.Hour)),
		}
		bumped := &api.Torrent{
			Hash:      metainfo.NewHashFromHex("3333333333333333333333333333333333333333"),
			Name:      "bumped",
			CreatedAt: utils.Ptr(base.Add(-time.Hour)),
			UpdatedAt: utils.Ptr(base.Add(2 * time.Hour)),
		}

		require.NoError(t, db.CreateTorrent(older))
		require.NoError(t, db.CreateTorrent(newer))
		require.NoError(t, db.CreateTorrent(bumped))

		got, err := db.GetTorrents()
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, "bumped", got[0].Name)
		assert.Equal(t, "newer", got[1].Name)
		assert.Equal(t, "older", got[2].Name)
	})
}

func TestCreateTorrent_SetsCreatedAtIfMissing(t *testing.T) {
	db := newTestDB(t)
	before := time.Now().Add(-time.Second)

	tor := &api.Torrent{
		Hash: metainfo.NewHashFromHex("4444444444444444444444444444444444444444"),
		Name: "no-timestamp",
	}
	require.NoError(t, db.CreateTorrent(tor))

	got, err := db.GetTorrent(tor.Hash)
	require.NoError(t, err)
	require.NotNil(t, got.CreatedAt)
	assert.True(t, got.CreatedAt.After(before), "CreatedAt should be auto-set on create")
}

func TestIsPosterUsed(t *testing.T) {
	db := newTestDB(t)

	poster := "https://img.example.com/abc.jpg"
	other := "https://img.example.com/xyz.jpg"

	tor := &api.Torrent{
		Hash:   metainfo.NewHashFromHex("5555555555555555555555555555555555555555"),
		Name:   "with-poster",
		Poster: utils.Ptr(poster),
	}
	require.NoError(t, db.CreateTorrent(tor))

	used, err := db.IsPosterUsed(poster)
	require.NoError(t, err)
	assert.True(t, used)

	used, err = db.IsPosterUsed(other)
	require.NoError(t, err)
	assert.False(t, used)

	require.NoError(t, db.DeleteTorrent(tor.Hash))
	used, err = db.IsPosterUsed(poster)
	require.NoError(t, err)
	assert.False(t, used)
}

func TestGetSettings_DefaultsWhenEmpty(t *testing.T) {
	db := newTestDB(t)

	s, err := db.GetSettings()
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotNil(t, s.Auth)
	require.NotNil(t, s.Auth.Enabled)
	assert.False(t, *s.Auth.Enabled)
	require.NotNil(t, s.HTTPServerPort)
	assert.Equal(t, 8090, *s.HTTPServerPort)
	require.NotNil(t, s.MaxMemory)
	assert.Equal(t, int64(1024*1024*1024), *s.MaxMemory)
	require.NotNil(t, s.ReadaheadPercentage)
	assert.Equal(t, 90, *s.ReadaheadPercentage)
}

func TestGetSettings_DefaultsDoNotLeakAcrossInstances(t *testing.T) {
	// Guard against the "shared package-level default" foot-gun.
	dbA := newTestDB(t)
	dbB := newTestDB(t)

	sA, err := dbA.GetSettings()
	require.NoError(t, err)
	require.NotNil(t, sA.Auth)

	enabled := true
	sA.Auth.Enabled = &enabled
	require.NoError(t, dbA.UpdateSettings(sA))

	sB, err := dbB.GetSettings()
	require.NoError(t, err)
	require.NotNil(t, sB.Auth)
	require.NotNil(t, sB.Auth.Enabled)
	assert.False(t, *sB.Auth.Enabled, "dbB defaults must not be mutated by dbA writes")
}

func TestGetSettings_LegacyBlobFillsDefaults(t *testing.T) {
	db := newTestDB(t)

	// Simulate a legacy settings blob that only carries a few fields and no JWT secret.
	legacy := map[string]any{
		"http_server_port": 7070,
	}
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)

	require.NoError(t, db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(settingsBucket)).Put([]byte("settings"), raw)
	}))

	s, err := db.GetSettings()
	require.NoError(t, err)
	require.NotNil(t, s.HTTPServerPort)
	assert.Equal(t, 7070, *s.HTTPServerPort, "explicit field preserved")
	// All other fields filled from defaults.
	require.NotNil(t, s.Auth)
	require.NotNil(t, s.DisableIpv6)
	require.NotNil(t, s.EnableDownloader)
	require.NotNil(t, s.FileStoragePath)
	require.NotNil(t, s.LogFormat)
	require.NotNil(t, s.LogLevel)
	require.NotNil(t, s.LogStoreSize)
	require.NotNil(t, s.MaxMemory)
	require.NotNil(t, s.ReadaheadPercentage)

	// Defaults must have been persisted, so a subsequent direct read returns the merged blob.
	var stored internalSettings
	require.NoError(t, db.db.View(func(tx *bbolt.Tx) error {
		v := tx.Bucket([]byte(settingsBucket)).Get([]byte("settings"))
		return json.Unmarshal(v, &stored)
	}))
	require.NotNil(t, stored.Settings.HTTPServerPort)
	assert.Equal(t, 7070, *stored.Settings.HTTPServerPort)
	require.NotNil(t, stored.Settings.Auth)
}

func TestGetSettings_CorruptJSON(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(settingsBucket)).Put([]byte("settings"), []byte("{not-json"))
	}))

	_, err := db.GetSettings()
	require.Error(t, err)
}

func TestGetTorrent_CorruptJSON(t *testing.T) {
	db := newTestDB(t)
	hash := metainfo.NewHashFromHex("6666666666666666666666666666666666666666")
	require.NoError(t, db.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(torrentsBucket)).Put(hash.Bytes(), []byte("{bogus"))
	}))

	_, err := db.GetTorrent(hash)
	require.Error(t, err)

	_, err = db.GetTorrents()
	require.Error(t, err)
}

func TestUpdateSettings_PreservesJWTSecret(t *testing.T) {
	db := newTestDB(t)

	secret, err := db.GetJWTSecret()
	require.NoError(t, err)
	require.NotEmpty(t, secret)

	// Round-trip Settings — the JWT secret lives on internalSettings and must survive.
	s, err := db.GetSettings()
	require.NoError(t, err)
	port := 9999
	s.HTTPServerPort = &port
	require.NoError(t, db.UpdateSettings(s))

	gotSecret, err := db.GetJWTSecret()
	require.NoError(t, err)
	assert.Equal(t, secret, gotSecret, "JWT secret must persist across UpdateSettings")
}

func TestGetJWTSecret(t *testing.T) {
	t.Run("creates and persists on first call", func(t *testing.T) {
		db := newTestDB(t)

		first, err := db.GetJWTSecret()
		require.NoError(t, err)
		require.NotEmpty(t, first)
		// hex-encoded 32 bytes = 64 chars.
		assert.Len(t, first, 64)

		second, err := db.GetJWTSecret()
		require.NoError(t, err)
		assert.Equal(t, first, second, "GetJWTSecret should be idempotent")
	})

	t.Run("survives reopen", func(t *testing.T) {
		path := tempfile(t)
		db, err := NewBBoltDB(path)
		require.NoError(t, err)
		first, err := db.GetJWTSecret()
		require.NoError(t, err)
		require.NoError(t, db.Close())

		reopened, err := NewBBoltDB(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })

		got, err := reopened.GetJWTSecret()
		require.NoError(t, err)
		assert.Equal(t, first, got, "JWT secret must survive a reopen")
	})

	t.Run("does not leak into api.Settings", func(t *testing.T) {
		// Ensure the JWT field is stripped from the exposed *api.Settings.
		// api.Settings has no JWTSecret field, so this is a structural guarantee — but
		// double-check by round-tripping through JSON.
		db := newTestDB(t)
		_, err := db.GetJWTSecret()
		require.NoError(t, err)

		s, err := db.GetSettings()
		require.NoError(t, err)
		raw, err := json.Marshal(s)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "jwt_secret")
	})
}

func TestHistory_GetEmpty(t *testing.T) {
	db := newTestDB(t)
	got, err := db.GetHistory()
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestHistory_GetEntryNotFound(t *testing.T) {
	db := newTestDB(t)
	_, err := db.GetHistoryEntry("missing-key")
	assert.ErrorIs(t, err, ErrHistoryNotFound)
}

func TestHistory_SetAndGet(t *testing.T) {
	db := newTestDB(t)
	payload := json.RawMessage(`{"id":42,"watched":true}`)
	require.NoError(t, db.SetHistoryEntry("title:42", payload))

	got, err := db.GetHistoryEntry("title:42")
	require.NoError(t, err)
	assert.JSONEq(t, string(payload), string(got))

	all, err := db.GetHistory()
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.JSONEq(t, string(payload), string(all["title:42"]))
}

func TestHistory_SetOverwrites(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.SetHistoryEntry("k", []byte(`{"v":1}`)))
	require.NoError(t, db.SetHistoryEntry("k", []byte(`{"v":2}`)))

	got, err := db.GetHistoryEntry("k")
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":2}`, string(got))
}

func TestHistory_SetCopiesInputBuffer(t *testing.T) {
	// SetHistoryEntry must not retain a reference to the caller's slice.
	db := newTestDB(t)
	buf := []byte(`{"v":1}`)
	require.NoError(t, db.SetHistoryEntry("k", buf))

	// Mutate the caller's buffer in-place — stored value must be unaffected.
	for i := range buf {
		buf[i] = 'x'
	}

	got, err := db.GetHistoryEntry("k")
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1}`, string(got))
}

func TestHistory_GetReturnsIndependentCopy(t *testing.T) {
	// GetHistoryEntry must return a copy that is safe to mutate after the View tx closes.
	db := newTestDB(t)
	require.NoError(t, db.SetHistoryEntry("k", []byte(`{"v":1}`)))

	got, err := db.GetHistoryEntry("k")
	require.NoError(t, err)
	for i := range got {
		got[i] = 'z'
	}

	again, err := db.GetHistoryEntry("k")
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1}`, string(again))
}

func TestHistory_GetHistoryReturnsIndependentCopies(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.SetHistoryEntry("a", []byte(`{"v":1}`)))
	require.NoError(t, db.SetHistoryEntry("b", []byte(`{"v":2}`)))

	all, err := db.GetHistory()
	require.NoError(t, err)
	require.Len(t, all, 2)

	// Mutating the returned bytes must not affect a subsequent read.
	for k := range all {
		buf := all[k]
		for i := range buf {
			buf[i] = '!'
		}
	}

	a, err := db.GetHistoryEntry("a")
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1}`, string(a))
	b, err := db.GetHistoryEntry("b")
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":2}`, string(b))
}

func TestHistory_LargeValueRoundTrip(t *testing.T) {
	// bbolt allows large values; sanity-check a ~256KB payload round-trips intact.
	db := newTestDB(t)
	big := make([]byte, 256*1024)
	for i := range big {
		big[i] = byte(i % 251)
	}
	wrapped, err := json.Marshal(map[string]string{"blob": string(big)})
	require.NoError(t, err)

	require.NoError(t, db.SetHistoryEntry("big", wrapped))
	got, err := db.GetHistoryEntry("big")
	require.NoError(t, err)
	assert.Equal(t, len(wrapped), len(got))
	assert.True(t, json.Valid(got))
}

func TestHistory_ConcurrentDistinctKeys(t *testing.T) {
	db := newTestDB(t)

	const writers = 8
	const perWriter = 25

	var wg sync.WaitGroup
	wg.Add(writers)
	for w := 0; w < writers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				key := fmt.Sprintf("w%d-k%d", w, i)
				val := fmt.Appendf(nil, `{"w":%d,"i":%d}`, w, i)
				if err := db.SetHistoryEntry(key, val); err != nil {
					t.Errorf("SetHistoryEntry: %v", err)
					return
				}
				got, err := db.GetHistoryEntry(key)
				if err != nil {
					t.Errorf("GetHistoryEntry: %v", err)
					return
				}
				if string(got) != string(val) {
					t.Errorf("got %s want %s", got, val)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	all, err := db.GetHistory()
	require.NoError(t, err)
	assert.Len(t, all, writers*perWriter)
}

func TestTorrents_ConcurrentDistinctHashes(t *testing.T) {
	db := newTestDB(t)

	const n = 32
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			// Build a unique 40-hex hash from i.
			hex := fmt.Sprintf("%040x", i+1)
			tor := &api.Torrent{
				Hash: metainfo.NewHashFromHex(hex),
				Name: fmt.Sprintf("t%d", i),
			}
			if err := db.CreateTorrent(tor); err != nil {
				t.Errorf("CreateTorrent: %v", err)
				return
			}
			got, err := db.GetTorrent(tor.Hash)
			if err != nil {
				t.Errorf("GetTorrent: %v", err)
				return
			}
			if got.Name != tor.Name {
				t.Errorf("got %s want %s", got.Name, tor.Name)
			}
		}(i)
	}
	wg.Wait()

	all, err := db.GetTorrents()
	require.NoError(t, err)
	assert.Len(t, all, n)
}

func TestNewBBoltDB_NestedTempPath(t *testing.T) {
	// Sanity: opening with a normal path under TempDir succeeds and creates all buckets.
	path := filepath.Join(t.TempDir(), "nested.db")
	db, err := NewBBoltDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	require.NoError(t, db.db.View(func(tx *bbolt.Tx) error {
		for _, name := range []string{torrentsBucket, settingsBucket, historyBucket, downloadsMetaBucket} {
			if tx.Bucket([]byte(name)) == nil {
				return fmt.Errorf("bucket %q missing", name)
			}
		}
		return nil
	}))
}

func TestDownloadsMeta_GetEmpty(t *testing.T) {
	db := newTestDB(t)
	got, err := db.GetDownloadsMeta()
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestDownloadsMeta_SetAndGet(t *testing.T) {
	db := newTestDB(t)
	hash := "08ada5a7a6183aae1e09d831df6748d566095a10"
	payload := []byte(`{"type":"tv","id":76479,"season":5}`)
	require.NoError(t, db.SetDownloadsMeta(hash, payload))

	all, err := db.GetDownloadsMeta()
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.JSONEq(t, string(payload), string(all[hash]))
}

func TestDownloadsMeta_SetOverwrites(t *testing.T) {
	db := newTestDB(t)
	hash := "08ada5a7a6183aae1e09d831df6748d566095a10"
	require.NoError(t, db.SetDownloadsMeta(hash, []byte(`{"season":1}`)))
	require.NoError(t, db.SetDownloadsMeta(hash, []byte(`{"season":2}`)))

	all, err := db.GetDownloadsMeta()
	require.NoError(t, err)
	assert.JSONEq(t, `{"season":2}`, string(all[hash]))
}

func TestDownloadsMeta_SetCopiesInputBuffer(t *testing.T) {
	// Must not retain a reference to the caller's slice.
	db := newTestDB(t)
	hash := "08ada5a7a6183aae1e09d831df6748d566095a10"
	buf := []byte(`{"v":1}`)
	require.NoError(t, db.SetDownloadsMeta(hash, buf))
	for i := range buf {
		buf[i] = 'x'
	}
	all, err := db.GetDownloadsMeta()
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1}`, string(all[hash]))
}

func TestDownloadsMeta_DeleteEntry(t *testing.T) {
	db := newTestDB(t)
	hash := "08ada5a7a6183aae1e09d831df6748d566095a10"
	require.NoError(t, db.SetDownloadsMeta(hash, []byte(`{"x":1}`)))
	require.NoError(t, db.DeleteDownloadsMeta(hash))

	all, err := db.GetDownloadsMeta()
	require.NoError(t, err)
	assert.Empty(t, all)
}

// DeleteTorrent must cascade-remove the torrent's downloads-meta entry so stale
// artwork does not linger after the torrent is gone.
func TestDownloadsMeta_DeleteTorrentCascades(t *testing.T) {
	db := newTestDB(t)
	hash := metainfo.NewHashFromHex("08ada5a7a6183aae1e09d831df6748d566095a10")

	require.NoError(t, db.CreateTorrent(&api.Torrent{Hash: hash, Name: "Sintel"}))
	require.NoError(t, db.SetDownloadsMeta(hash.HexString(), []byte(`{"type":"movie"}`)))

	require.NoError(t, db.DeleteTorrent(hash))

	all, err := db.GetDownloadsMeta()
	require.NoError(t, err)
	assert.Empty(t, all, "meta entry should be gone after the torrent is deleted")
}

// srvcache — серверный кэш (тёплый старт): round-trip и отсутствие ключа.
func TestServerCacheRoundtrip(t *testing.T) {
	db := newTestDB(t)

	if _, err := db.GetServerCache("home_feed:ru"); err == nil {
		t.Fatal("ожидал ошибку на отсутствующем ключе")
	}
	blob := []byte(`{"data":{"rows":[{"key":"popular"}]},"exp":"2026-07-04T00:00:00Z"}`)
	if err := db.SetServerCache("home_feed:ru", blob); err != nil {
		t.Fatalf("set: %v", err)
	}
	got, err := db.GetServerCache("home_feed:ru")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(got) != string(blob) {
		t.Fatalf("round-trip mismatch: %s", got)
	}
}
