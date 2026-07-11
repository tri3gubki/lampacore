// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/auth"
	"github.com/tri3gubki/palinkacore/internal/utils"
	"go.etcd.io/bbolt"
)

const (
	torrentsBucket      = "torrents"
	settingsBucket      = "settings"
	historyBucket       = "history"
	downloadsMetaBucket = "downloads_meta"
	stateBucket         = "state"
	srvCacheBucket      = "srvcache"
)

var _ DatabaseInterface = (*BBoltDB)(nil)

var (
	ErrTorrentExists    = errors.New("torrent already exists")
	ErrTorrentNotFound  = errors.New("torrent not found")
	ErrHistoryNotFound  = errors.New("history entry not found")
	ErrStateNotFound    = errors.New("state entry not found")
	errBucketNotFound   = errors.New("bucket not found")
	errSettingsNotFound = errors.New("settings not found")

	defaultSettings = internalSettings{
		Settings: api.Settings{
			Auth:        &api.Auth{Enabled: utils.Ptr(false)},
			DisableIpv6: utils.Ptr(false),
			// «Из коробки»: фоновый загрузчик ВКЛ, хранилище = том контейнера
			// /downloads (Dockerfile VOLUME). Иначе на свежей установке «Скачать»
			// молча не качает, пока владелец не настроит вручную (BUGS №1).
			// Существующие установки не затрагиваются: merge заполняет дефолт
			// только при nil, заданное значение остаётся.
			EnableDownloader:    utils.Ptr(true),
			FileStoragePath:     utils.Ptr("/downloads"),
			HTTPServerPort:      utils.Ptr(8090),
			LogFormat:           utils.Ptr(api.Text),
			LogLevel:            utils.Ptr(slog.LevelInfo),
			LogStoreSize:        utils.Ptr(100),
			MaxMemory:           utils.Ptr(int64(1024 * 1024 * 1024)), // 1 ГБ кэш стрима по умолчанию (выбирается в UI Лампы 256МБ–3ГБ)
			ReadaheadPercentage: utils.Ptr(90),
		},
	}
)

type BBoltDB struct {
	db *bbolt.DB
}

type internalSettings struct {
	api.Settings
	JWTSecret string `json:"jwt_secret,omitempty"`
}

func NewBBoltDB(path string) (*BBoltDB, error) {
	db, err := bbolt.Open(path, 0600, &bbolt.Options{Timeout: 1 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	err = db.Update(func(tx *bbolt.Tx) error {
		if _, err := tx.CreateBucketIfNotExists([]byte(torrentsBucket)); err != nil {
			return fmt.Errorf("failed to create torrents bucket: %w", err)
		}
		if _, err := tx.CreateBucketIfNotExists([]byte(settingsBucket)); err != nil {
			return fmt.Errorf("failed to create settings bucket: %w", err)
		}
		if _, err := tx.CreateBucketIfNotExists([]byte(historyBucket)); err != nil {
			return fmt.Errorf("failed to create history bucket: %w", err)
		}
		if _, err := tx.CreateBucketIfNotExists([]byte(downloadsMetaBucket)); err != nil {
			return fmt.Errorf("failed to create downloads_meta bucket: %w", err)
		}
		if _, err := tx.CreateBucketIfNotExists([]byte(stateBucket)); err != nil {
			return fmt.Errorf("failed to create state bucket: %w", err)
		}
		if _, err := tx.CreateBucketIfNotExists([]byte(srvCacheBucket)); err != nil {
			return fmt.Errorf("failed to create srvcache bucket: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &BBoltDB{db: db}, nil
}

func (b *BBoltDB) Close() error {
	return b.db.Close()
}

func (b *BBoltDB) CreateTorrent(t *api.Torrent) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(torrentsBucket))
		if bucket == nil {
			return errBucketNotFound
		}

		if v := bucket.Get(t.Hash.Bytes()); v != nil {
			return ErrTorrentExists
		}

		if t.CreatedAt == nil {
			t.CreatedAt = utils.Ptr(time.Now())
		}

		encoded, err := json.Marshal(t)
		if err != nil {
			return fmt.Errorf("failed to marshal torrent: %w", err)
		}

		return bucket.Put(t.Hash.Bytes(), encoded)
	})
}

func (b *BBoltDB) GetTorrents() ([]*api.Torrent, error) {
	var ts []*api.Torrent

	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(torrentsBucket))
		if bucket == nil {
			return errBucketNotFound
		}

		return bucket.ForEach(func(_, v []byte) error {
			var t api.Torrent
			if err := json.Unmarshal(v, &t); err != nil {
				return fmt.Errorf("failed to unmarshal torrent: %w", err)
			}
			ts = append(ts, &t)
			return nil
		})
	})

	slices.SortFunc(ts, func(a, b *api.Torrent) int {
		timeA := utils.Val(a.CreatedAt)
		if a.UpdatedAt != nil {
			timeA = *a.UpdatedAt
		}
		timeB := utils.Val(b.CreatedAt)
		if b.UpdatedAt != nil {
			timeB = *b.UpdatedAt
		}

		if timeA.Before(timeB) {
			return 1
		} else if timeA.After(timeB) {
			return -1
		}

		return 0
	})

	return ts, err
}

func (b *BBoltDB) GetTorrent(ih metainfo.Hash) (*api.Torrent, error) {
	var t api.Torrent

	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(torrentsBucket))
		if bucket == nil {
			return errBucketNotFound
		}

		v := bucket.Get(ih.Bytes())
		if v == nil {
			return ErrTorrentNotFound
		}

		if err := json.Unmarshal(v, &t); err != nil {
			return fmt.Errorf("failed to unmarshal torrent: %w", err)
		}
		return nil
	})

	return &t, err
}

func (b *BBoltDB) IsPosterUsed(posterID string) (bool, error) {
	var count int
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(torrentsBucket))
		if bucket == nil {
			return errBucketNotFound
		}

		return bucket.ForEach(func(k, v []byte) error {
			if strings.Contains(string(v), posterID) {
				count++
			}
			return nil
		})
	})

	if err != nil {
		return false, err
	}

	return count > 0, nil
}

func (b *BBoltDB) UpdateTorrent(t *api.Torrent) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(torrentsBucket))
		if bucket == nil {
			return errBucketNotFound
		}

		encoded, err := json.Marshal(t)
		if err != nil {
			return fmt.Errorf("failed to marshal torrent: %w", err)
		}

		return bucket.Put(t.Hash.Bytes(), encoded)
	})
}

func (b *BBoltDB) DeleteTorrent(ih metainfo.Hash) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(torrentsBucket))
		if bucket == nil {
			return errBucketNotFound
		}
		// Cascade: drop the downloads-meta entry for this torrent (best-effort;
		// the bucket exists from init, but guard in case of an old DB file).
		if mb := tx.Bucket([]byte(downloadsMetaBucket)); mb != nil {
			_ = mb.Delete([]byte(ih.HexString()))
		}
		return bucket.Delete(ih.Bytes())
	})
}

func (b *BBoltDB) getInternalSettings(tx *bbolt.Tx) (*internalSettings, error) {
	var s internalSettings

	bucket := tx.Bucket([]byte(settingsBucket))
	if bucket == nil {
		return nil, errBucketNotFound
	}

	v := bucket.Get([]byte("settings"))
	if v == nil {
		return nil, errSettingsNotFound
	}

	if err := json.Unmarshal(v, &s); err != nil {
		return nil, fmt.Errorf("failed to unmarshal settings: %w", err)
	}
	return &s, nil
}

func (b *BBoltDB) GetSettings() (*api.Settings, error) {
	var s *internalSettings
	var needsUpdate bool

	err := b.db.Update(func(tx *bbolt.Tx) error {
		var err error
		s, err = b.getInternalSettings(tx)
		if err != nil {
			if errors.Is(err, errSettingsNotFound) {
				// Return a copy, never the shared package-level default: callers
				// (and the controller's in-memory settings) reassign and mutate
				// these fields, which must not leak across databases or instances.
				clone := defaultSettings
				if defaultSettings.Settings.Auth != nil {
					authCopy := *defaultSettings.Settings.Auth
					clone.Settings.Auth = &authCopy
				}
				s = &clone
				needsUpdate = true
				return nil
			}
			return err
		}

		// Merge with default settings to ensure no nil pointers on missing values.
		if s.Settings.Auth == nil {
			needsUpdate = true
			s.Settings.Auth = defaultSettings.Auth
		}
		if s.Settings.DisableIpv6 == nil {
			needsUpdate = true
			s.Settings.DisableIpv6 = defaultSettings.Settings.DisableIpv6
		}
		if s.Settings.EnableDownloader == nil {
			needsUpdate = true
			s.Settings.EnableDownloader = defaultSettings.Settings.EnableDownloader
		}
		if s.Settings.FileStoragePath == nil {
			needsUpdate = true
			s.Settings.FileStoragePath = defaultSettings.Settings.FileStoragePath
		}
		if s.Settings.HTTPServerPort == nil {
			needsUpdate = true
			s.Settings.HTTPServerPort = defaultSettings.Settings.HTTPServerPort
		}
		if s.Settings.LogFormat == nil {
			needsUpdate = true
			s.Settings.LogFormat = defaultSettings.Settings.LogFormat
		}
		if s.Settings.LogLevel == nil {
			needsUpdate = true
			s.Settings.LogLevel = defaultSettings.Settings.LogLevel
		}
		if s.Settings.LogStoreSize == nil {
			needsUpdate = true
			s.Settings.LogStoreSize = defaultSettings.Settings.LogStoreSize
		}
		if s.Settings.MaxMemory == nil {
			needsUpdate = true
			s.Settings.MaxMemory = defaultSettings.Settings.MaxMemory
		}
		if s.Settings.ReadaheadPercentage == nil {
			needsUpdate = true
			s.Settings.ReadaheadPercentage = defaultSettings.Settings.ReadaheadPercentage
		}

		if needsUpdate {
			return b.updateSettings(tx, &s.Settings)
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return &s.Settings, nil
}

func (b *BBoltDB) UpdateSettings(s *api.Settings) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		return b.updateSettings(tx, s)
	})
}

func (b *BBoltDB) updateSettings(tx *bbolt.Tx, s *api.Settings) error {
	bucket := tx.Bucket([]byte(settingsBucket))
	if bucket == nil {
		return errBucketNotFound
	}

	is, err := b.getInternalSettings(tx)
	if err != nil && !errors.Is(err, errSettingsNotFound) {
		return err
	}

	if is == nil {
		is = &internalSettings{}
	}

	is.Settings = *s

	encoded, err := json.Marshal(is)
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}

	return bucket.Put([]byte("settings"), encoded)
}

func (b *BBoltDB) GetJWTSecret() (string, error) {
	var secret string
	err := b.db.Update(func(tx *bbolt.Tx) error {
		is, err := b.getInternalSettings(tx)
		if err != nil && !errors.Is(err, errSettingsNotFound) {
			return err
		}

		if is == nil {
			is = &defaultSettings
		}

		if is.JWTSecret != "" {
			secret = is.JWTSecret
			return nil
		}

		newSecret, err := auth.GenerateJWTSecret()
		if err != nil {
			return err
		}
		secret = newSecret
		is.JWTSecret = newSecret

		encoded, err := json.Marshal(is)
		if err != nil {
			return fmt.Errorf("failed to marshal settings: %w", err)
		}
		return tx.Bucket([]byte(settingsBucket)).Put([]byte("settings"), encoded)
	})

	return secret, err
}

// GetHistory returns all watched-history entries keyed by id. Values are opaque
// JSON blobs written by the client (Palinka's per-title "last watched" widget).
func (b *BBoltDB) GetHistory() (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage)
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(historyBucket))
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			cp := make([]byte, len(v))
			copy(cp, v)
			out[string(k)] = cp
			return nil
		})
	})
	return out, err
}

// GetHistoryEntry returns a single history entry, or ErrHistoryNotFound.
func (b *BBoltDB) GetHistoryEntry(key string) (json.RawMessage, error) {
	var out json.RawMessage
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(historyBucket))
		if bucket == nil {
			return ErrHistoryNotFound
		}
		v := bucket.Get([]byte(key))
		if v == nil {
			return ErrHistoryNotFound
		}
		out = make([]byte, len(v))
		copy(out, v)
		return nil
	})
	return out, err
}

// SetHistoryEntry stores (or overwrites) a history entry by key.
func (b *BBoltDB) SetHistoryEntry(key string, value []byte) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(historyBucket))
		if bucket == nil {
			return errBucketNotFound
		}
		cp := make([]byte, len(value))
		copy(cp, value)
		return bucket.Put([]byte(key), cp)
	})
}

// GetState returns all cross-device state blobs keyed by name (P4: "favorite",
// "timeline", …). Values are opaque JSON written by the client. Kept in a bucket
// SEPARATE from history so the client's per-title history hydration is not
// polluted by these large state blobs.
func (b *BBoltDB) GetState() (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage)
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(stateBucket))
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			cp := make([]byte, len(v))
			copy(cp, v)
			out[string(k)] = cp
			return nil
		})
	})
	return out, err
}

// GetStateEntry returns a single state blob, or ErrStateNotFound.
func (b *BBoltDB) GetStateEntry(key string) (json.RawMessage, error) {
	var out json.RawMessage
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(stateBucket))
		if bucket == nil {
			return ErrStateNotFound
		}
		v := bucket.Get([]byte(key))
		if v == nil {
			return ErrStateNotFound
		}
		out = make([]byte, len(v))
		copy(out, v)
		return nil
	})
	return out, err
}

// SetStateEntry stores (or overwrites) a state blob by key.
func (b *BBoltDB) SetStateEntry(key string, value []byte) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(stateBucket))
		if bucket == nil {
			return errBucketNotFound
		}
		cp := make([]byte, len(value))
		copy(cp, value)
		return bucket.Put([]byte(key), cp)
	})
}

// GetDownloadsMeta returns the whole infohash→meta map for hydration.
func (b *BBoltDB) GetDownloadsMeta() (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage)
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(downloadsMetaBucket))
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			cp := make([]byte, len(v))
			copy(cp, v)
			out[string(k)] = cp
			return nil
		})
	})
	return out, err
}

// SetDownloadsMeta stores the meta JSON for a torrent (keyed by infohash hex).
func (b *BBoltDB) SetDownloadsMeta(hash string, value []byte) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(downloadsMetaBucket))
		if bucket == nil {
			return errBucketNotFound
		}
		cp := make([]byte, len(value))
		copy(cp, value)
		return bucket.Put([]byte(hash), cp)
	})
}

// DeleteDownloadsMeta removes a meta entry (also done as a cascade in DeleteTorrent).
func (b *BBoltDB) DeleteDownloadsMeta(hash string) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(downloadsMetaBucket))
		if bucket == nil {
			return errBucketNotFound
		}
		return bucket.Delete([]byte(hash))
	})
}

// --- srvcache: СЕРВЕРНЫЙ key→blob кэш (не отдаётся клиентам, в отличие от
// state) — тёплый старт: собранная лента Главной переживает рестарт. ---

// GetServerCache returns a server-side cache blob, or ErrStateNotFound.
func (b *BBoltDB) GetServerCache(key string) ([]byte, error) {
	var out []byte
	err := b.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(srvCacheBucket))
		if bucket == nil {
			return ErrStateNotFound
		}
		v := bucket.Get([]byte(key))
		if v == nil {
			return ErrStateNotFound
		}
		out = make([]byte, len(v))
		copy(out, v)
		return nil
	})
	return out, err
}

// SetServerCache stores (or overwrites) a server-side cache blob by key.
func (b *BBoltDB) SetServerCache(key string, value []byte) error {
	return b.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(srvCacheBucket))
		if bucket == nil {
			return errBucketNotFound
		}
		cp := make([]byte, len(value))
		copy(cp, value)
		return bucket.Put([]byte(key), cp)
	})
}
