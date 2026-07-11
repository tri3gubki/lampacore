// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package storage

import (
	"container/list"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// ErrPieceNotAvailable is returned when trying to read a piece that is not in memory.
var ErrPieceNotAvailable = errors.New("piece not available in memory")

// ErrInsufficientMemory is returned when memory allocation fails even after attempting
// to evict existing pieces to free up space.
var ErrInsufficientMemory = errors.New("insufficient memory after eviction")

// Client implements the storage.Client interface from anacrolix/torrent.
// It provides a piece-level in-memory storage solution with a global memory limit
// and an LRU eviction policy for multiple torrents.
//
// LOCK ORDERING INVARIANT (acquire in this order, NEVER reverse):
//
//		Client.mu  →  torrentState.mu  →  pieceData.mu
//
//	  - Client.mu guards the pieces/torrents maps, the LRU list, used/maxMemory,
//	    and each pieceData.lruElem.
//	  - torrentState.mu guards a torrent's pieceMemory counter.
//	  - pieceData.mu guards that piece's data/complete fields.
//
// A goroutine may hold an outer lock while taking an inner one (e.g. eviction
// holds Client.mu and reaches down to pieceData.mu to null a slice safely), but
// must NEVER take an outer lock while holding an inner one — that would deadlock
// against eviction. Methods that need only an inner lock (ReadAt/WriteAt take
// just pieceData.mu) first resolve the *pieceData under Client.mu, release it,
// then lock pieceData.mu — so they never nest in reverse.
type Client struct {
	mu        sync.RWMutex
	maxMemory int64
	// used is the total memory currently consumed by piece data.
	used int64

	// pieces stores the metadata and data for each piece across all torrents.
	pieces map[pieceKey]*pieceData
	// lru is the global least-recently-used list for all pieces.
	lru *list.List
	// closeCh is closed when the client is fully shut down.
	closeCh chan struct{}

	// torrents tracks the state for each torrent being managed.
	torrents map[metainfo.Hash]*torrentState

	// onEvict, if set, is invoked (asynchronously, without holding any client
	// locks) with the pieces whose data was just evicted. The controller uses
	// it to call anacrolix Piece.UpdateCompletion — otherwise the torrent
	// client keeps believing evicted pieces are complete: readers stall on
	// "complete" pieces with no data, DownloadPieces no-ops, and ?stat lies
	// to the frontend preload gate.
	onEvict func(evicted map[metainfo.Hash][]int)

	logger *slog.Logger
}

// MemoryStats represents global memory usage statistics.
type MemoryStats struct {
	ActiveTorrents int   // Number of active torrents using memory.
	MaxMemory      int64 // Maximum memory allowed in bytes.
	TotalPieces    int   // Total number of pieces in memory.
	UsedMemory     int64 // Current memory used in bytes.
}

// PieceInfo represents information about a torrent piece that we are actively managing.
type PieceInfo struct {
	Complete bool  // Whether the piece is marked as complete.
	InMemory bool  // Whether the piece data is currently in memory.
	Index    int   // Piece index.
	Size     int64 // Piece size in bytes.
}

// TorrentMemoryStats contains statistics about a torrent that the storage is actively managing.
type TorrentMemoryStats struct {
	CompletedSize         int64       // Total size of completed pieces.
	InMemory              int         // Number of pieces currently in memory.
	InMemorySize          int64       // Total size of pieces currently in memory.
	MemoryStats           MemoryStats // Global memory usage statistics.
	MemoryUsagePercentage float64     // Percentage of maximum memory used by this torrent (0-100)
	Pieces                []PieceInfo // All pieces we are managing (both completed and not completed).
	TotalPieces           int         // Total number of pieces in the torrent, from metadata.
	TotalSize             int64       // Total size of all managed pieces in bytes.
}

// pieceKey is a unique identifier for a piece within a specific torrent.
type pieceKey struct {
	hash  metainfo.Hash
	index int
}

// pieceData holds the data and state for a single torrent piece.
type pieceData struct {
	data      []byte        // The actual piece data, nil if not in memory.
	complete  bool          // True if the piece has been successfully downloaded and verified.
	lruElem   *list.Element // Pointer to the piece's element in the global LRU list.
	mu        sync.RWMutex
	pieceSize int64 // The expected size of the piece.
}

// torrentState holds the state specific to a single torrent.
type torrentState struct {
	mu          sync.RWMutex
	pieceHashes []metainfo.Hash // The SHA1 hashes of all pieces in the torrent.
	pieceMemory int64           // Memory used by this torrent.
}

// NewClient creates a new memory-limited storage client.
func NewClient(maxMemory int64, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}

	c := &Client{
		maxMemory: maxMemory,
		pieces:    make(map[pieceKey]*pieceData),
		torrents:  make(map[metainfo.Hash]*torrentState),
		lru:       list.New(),
		closeCh:   make(chan struct{}),
		logger:    logger,
	}

	return c
}

// Close stops the client and cleans up, evicting all pieces from memory.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Clear all pieces. No onEvict notifications: the whole client is going
	// away, there is nothing left to resync.
	for key, pd := range c.pieces {
		c.evictPieceLocked(key, pd)
	}

	c.pieces = make(map[pieceKey]*pieceData)
	c.torrents = make(map[metainfo.Hash]*torrentState)
	c.lru.Init()
	c.used = 0

	close(c.closeCh)

	return nil
}

// SetOnEvict registers a callback fired after piece data is evicted. The
// callback runs in its own goroutine and must not assume any storage locks.
func (c *Client) SetOnEvict(fn func(evicted map[metainfo.Hash][]int)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onEvict = fn
}

// Closed returns a receive-only channel that is closed when the client
// has completed all cleanup operations and is fully shut down.
func (c *Client) Closed() <-chan struct{} {
	return c.closeCh
}

// ForceEvict can be used to manually trigger eviction down to a target memory usage.
func (c *Client) ForceEvict(target int64) {
	c.mu.Lock()
	evicted := c.evictDownToLocked(target)
	c.mu.Unlock()
	c.notifyEvicted(evicted)
}

// GetCompletedPieces returns a slice of piece indices that are marked as complete.
// Returns nil if the torrent doesn't exist.
func (c *Client) GetCompletedPieces(hash metainfo.Hash) []int {
	info, err := c.GetTorrentMemoryStats(hash)
	if err != nil {
		return nil
	}

	completed := make([]int, 0, len(info.Pieces))
	for _, piece := range info.Pieces {
		if piece.Complete {
			completed = append(completed, piece.Index)
		}
	}

	return completed
}

// GetCompletedProgress returns the percentage of managed pieces that are complete.
// Returns 0 if torrent doesn't exist or has no managed pieces.
func (c *Client) GetCompletedProgress(hash metainfo.Hash) float64 {
	c.mu.RLock()
	torrentState, ok := c.torrents[hash]
	if !ok {
		c.mu.RUnlock()
		return 0
	}
	c.mu.RUnlock()

	torrentState.mu.RLock()
	totalPieces := len(torrentState.pieceHashes)
	torrentState.mu.RUnlock()

	if totalPieces == 0 {
		return 0
	}

	info, err := c.GetTorrentMemoryStats(hash)
	if err != nil {
		return 0
	}

	// Count completed pieces.
	completedCount := 0
	for _, piece := range info.Pieces {
		if piece.Complete {
			completedCount++
		}
	}

	return float64(completedCount) / float64(totalPieces)
}

// GetIncompletePieces returns a slice of piece indices that are not marked as complete.
// Returns nil if the torrent doesn't exist.
func (c *Client) GetIncompletePieces(hash metainfo.Hash) []int {
	info, err := c.GetTorrentMemoryStats(hash)
	if err != nil {
		return nil
	}

	incomplete := make([]int, 0, len(info.Pieces))
	for _, piece := range info.Pieces {
		if !piece.Complete {
			incomplete = append(incomplete, piece.Index)
		}
	}

	return incomplete
}

// GetMemoryStats returns current global memory usage statistics.
func (c *Client) GetMemoryStats() MemoryStats {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var activeTorrents int
	for _, torrentState := range c.torrents {
		// Read pieceMemory directly under the already-held c.mu.RLock. Calling
		// the public GetTorrentMemoryUsage here would re-acquire c.mu.RLock,
		// which deadlocks if a writer (Lock) arrives between the two read locks.
		torrentState.mu.RLock()
		used := torrentState.pieceMemory
		torrentState.mu.RUnlock()
		if used > 0 {
			activeTorrents++
		}
	}

	return MemoryStats{
		ActiveTorrents: activeTorrents,
		MaxMemory:      c.maxMemory,
		TotalPieces:    len(c.pieces),
		UsedMemory:     c.used,
	}
}

// GetMemoryUsageProgress returns the percentage of memory currently used by a torrent.
// Returns 0 if torrent doesn't exist or has no managed pieces.
func (c *Client) GetMemoryUsageProgress(hash metainfo.Hash) float64 {
	info, err := c.GetTorrentMemoryStats(hash)
	if err != nil || info.TotalPieces == 0 {
		return 0
	}

	return float64(info.InMemorySize) / float64(info.MemoryStats.MaxMemory)
}

// GetPieceStatus returns detailed information about a specific piece that we are managing.
// Returns nil if the piece is not being managed by the storage.
func (c *Client) GetPieceStatus(hash metainfo.Hash, index int) *PieceInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()

	key := pieceKey{hash: hash, index: index}
	pd, exists := c.pieces[key]
	if !exists {
		return nil
	}

	pd.mu.RLock()
	defer pd.mu.RUnlock()

	return &PieceInfo{
		Complete: pd.complete,
		InMemory: pd.data != nil,
		Index:    index,
		Size:     pd.pieceSize,
	}
}

// GetPiecesInMemory returns a slice of piece indices that are currently in memory.
// Returns nil if the torrent doesn't exist.
func (c *Client) GetPiecesInMemory(hash metainfo.Hash) []int {
	info, err := c.GetTorrentMemoryStats(hash)
	if err != nil {
		return nil
	}

	inMemory := make([]int, 0, len(info.Pieces))
	for _, piece := range info.Pieces {
		if piece.InMemory {
			inMemory = append(inMemory, piece.Index)
		}
	}

	return inMemory
}

// GetTorrentMemoryStats returns statistics only about a torrent that the storage is actively managing.
// This includes pieces that have been created (via ReadAt or WriteAt) and are being tracked.
// Returns error if the torrent doesn't exist.
func (c *Client) GetTorrentMemoryStats(hash metainfo.Hash) (*TorrentMemoryStats, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Check if torrent exists.
	torrentState, exists := c.torrents[hash]
	if !exists {
		return nil, fmt.Errorf("torrent %s is not managed by storage", hash)
	}

	torrentState.mu.RLock()
	defer torrentState.mu.RUnlock()

	info := &TorrentMemoryStats{
		Pieces:      make([]PieceInfo, 0),
		TotalPieces: len(torrentState.pieceHashes),
	}

	// Get memory stats.
	info.MemoryStats.MaxMemory = c.maxMemory
	info.MemoryStats.UsedMemory = c.used

	// Iterate through all pieces and collect only those belonging to this torrent.
	for key, pd := range c.pieces {
		if key.hash == hash {
			pd.mu.RLock()

			pieceInfo := PieceInfo{
				Index:    key.index,
				Size:     pd.pieceSize,
				Complete: pd.complete,
				InMemory: pd.data != nil,
			}

			// Add to pieces list.
			info.Pieces = append(info.Pieces, pieceInfo)

			// Update totals.
			info.TotalSize += pd.pieceSize

			if pd.complete {
				info.CompletedSize += pd.pieceSize
			}

			if pd.data != nil {
				info.InMemory++
				info.InMemorySize += int64(len(pd.data))
			}

			pd.mu.RUnlock()
		}
	}

	// Computed after the piece loop — InMemorySize is only known here.
	// (Previously this was calculated before the loop and was always 0.)
	if info.MemoryStats.MaxMemory > 0 {
		info.MemoryUsagePercentage = float64(info.InMemorySize) / float64(info.MemoryStats.MaxMemory) * 100
	}

	// Sort pieces by index for consistent output.
	sort.Slice(info.Pieces, func(i, j int) bool {
		return info.Pieces[i].Index < info.Pieces[j].Index
	})

	return info, nil
}

// GetTorrentMemoryUsage returns memory usage for a specific torrent.
func (c *Client) GetTorrentMemoryUsage(hash metainfo.Hash) int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if torrentState, exists := c.torrents[hash]; exists {
		torrentState.mu.RLock()
		defer torrentState.mu.RUnlock()
		return torrentState.pieceMemory
	}

	return 0
}

// OpenTorrent implements the storage.Client interface. It is called when a new
// torrent is added to the torrent client.
func (c *Client) OpenTorrent(_ context.Context, info *metainfo.Info, hash metainfo.Hash) (storage.TorrentImpl, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Extract piece hashes from torrent info.
	// info.Pieces is a []byte containing concatenated SHA1 hashes (20 bytes each).
	pieceCount := info.NumPieces()
	pieceHashes := make([]metainfo.Hash, pieceCount)

	for i := 0; i < pieceCount; i++ {
		start := i * 20 // SHA1 is 20 bytes.
		end := start + 20
		if end > len(info.Pieces) {
			// This shouldn't happen with a valid torrent file, but we check for safety.
			c.logger.Error("invalid pieces length in torrent info",
				slog.String("hash", hash.HexString()),
				slog.Int("pieceIndex", i),
				slog.Int("piecesLength", len(info.Pieces)))
			return storage.TorrentImpl{}, errors.New("invalid pieces length in torrent info")
		}

		var h metainfo.Hash
		copy(h[:], info.Pieces[start:end])
		pieceHashes[i] = h
	}

	// Initialize torrent state with piece hashes.
	c.torrents[hash] = &torrentState{
		pieceHashes: pieceHashes,
	}

	// NB: TorrentImpl.Capacity намеренно НЕ объявляется. В anacrolix v1.61
	// reader.readAt при hasStorageCap() бесконечно рекурсит на ЛЮБОЙ ошибке
	// чтения (в их коде об этом честный TODO) — на закрытом торренте ридер
	// зацикливается навсегда и вешает отдачу. Синхронизация после eviction
	// идёт через onEvict → Piece.UpdateCompletion, capacity не нужна.
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl {
			return &pieceImpl{
				client: c,
				hash:   hash,
				index:  p.Index(),
				length: p.Length(),
			}
		},
		Close: func() error {
			return c.closeTorrent(hash)
		},
	}, nil
}

// SetMaxMemory updates the maximum memory limit for the storage client.
// If the new limit is lower than current usage, an eviction will be triggered
// to bring memory usage within the new limit. This operation is thread-safe.
func (c *Client) SetMaxMemory(maxMemory int64) {
	c.mu.Lock()

	c.maxMemory = maxMemory

	// Trigger eviction if current usage exceeds the new limit.
	var evicted []pieceKey
	if c.used > maxMemory {
		evicted = c.evictDownToLocked(maxMemory)
	}

	c.logger.Debug("updated memory limit",
		slog.Int64("newLimit", maxMemory),
		slog.Int64("currentUsed", c.used))
	c.mu.Unlock()

	c.notifyEvicted(evicted)
}

// allocatePiece allocates the data buffer for a piece, evicting LRU pieces
// first if needed. The whole check-evict-account-assign sequence runs under
// Client.mu: previously "is data nil?" and the used-bytes accounting lived
// under different locks, so (a) two concurrent WriteAt calls for the first
// chunks of a fresh piece both reserved memory (phantom used bytes that were
// never freed), and (b) an eviction running between the reservation and the
// data assignment orphaned the buffer with its accounting. The phantom bytes
// permanently shrank the effective cache until allocation failed outright —
// and a failed WriteAt makes anacrolix disable data download for the torrent
// for good.
func (c *Client) allocatePiece(key pieceKey, pd *pieceData) error {
	c.mu.Lock()

	pd.mu.RLock()
	allocated := pd.data != nil
	pd.mu.RUnlock()
	if allocated {
		c.mu.Unlock()
		return nil
	}

	size := pd.pieceSize
	var evicted []pieceKey
	if c.used+size > c.maxMemory {
		target := c.maxMemory - size
		if target < 0 {
			target = 0
		}

		beforeEvict := c.used
		evicted = c.evictDownToLocked(target)

		c.logger.Debug("memory allocation eviction",
			slog.Int64("needed", size),
			slog.Int64("before", beforeEvict),
			slog.Int64("after", c.used))

		if c.used+size > c.maxMemory {
			c.mu.Unlock()
			c.notifyEvicted(evicted)
			return ErrInsufficientMemory
		}
	}

	c.used += size
	pd.mu.Lock()
	pd.data = make([]byte, size)
	pd.mu.Unlock()

	// Only pieces holding data live in the LRU list.
	if pd.lruElem == nil {
		pd.lruElem = c.lru.PushFront(key)
	}

	if torrentState, exists := c.torrents[key.hash]; exists {
		torrentState.mu.Lock()
		torrentState.pieceMemory += size
		torrentState.mu.Unlock()
	}
	c.mu.Unlock()

	c.notifyEvicted(evicted)

	return nil
}

// notifyEvicted delivers eviction notifications to the registered callback.
// It runs the callback in a fresh goroutine and must be called WITHOUT
// holding c.mu: the callback reaches into anacrolix (Piece.UpdateCompletion
// → client lock → storage Completion() → c.mu), so a synchronous call under
// c.mu would deadlock.
func (c *Client) notifyEvicted(evicted []pieceKey) {
	if len(evicted) == 0 {
		return
	}

	c.mu.RLock()
	fn := c.onEvict
	c.mu.RUnlock()
	if fn == nil {
		return
	}

	byHash := make(map[metainfo.Hash][]int)
	for _, key := range evicted {
		byHash[key.hash] = append(byHash[key.hash], key.index)
	}

	go fn(byHash)
}

// closeTorrent removes all pieces associated with a specific torrent from memory and
// cleans up the torrent's state.
func (c *Client) closeTorrent(hash metainfo.Hash) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Remove all pieces for this torrent. Unlike eviction, here the map
	// entries are deleted too: the torrent is gone, nothing will ever query
	// their Completion again.
	var totalEvicted int64
	for key, pd := range c.pieces {
		if key.hash == hash {
			totalEvicted += c.evictPieceLocked(key, pd)
			delete(c.pieces, key)
		}
	}

	// Remove torrent state.
	delete(c.torrents, hash)

	c.logger.Debug("closed torrent",
		slog.String("hash", hash.HexString()),
		slog.Int64("evicted", totalEvicted))

	return nil
}

// evictDownToLocked evicts pieces from the LRU list until the total memory
// usage is at or below the target, returning the keys of pieces whose data
// was dropped (the caller must pass them to notifyEvicted AFTER releasing
// c.mu). It must be called with the client's mutex held.
//
// Two passes: complete pieces first (losing one only costs a re-download on
// demand), then — only if the target still isn't met — partially downloaded
// pieces too. Evicting an in-flight piece discards download progress and
// makes its MarkComplete fail, so it is the last resort, but it still beats
// failing the allocation: anacrolix reacts to a failed WriteAt by disabling
// data download for the whole torrent.
func (c *Client) evictDownToLocked(target int64) []pieceKey {
	if c.used <= target {
		return nil
	}

	var evicted []pieceKey
	var evictedBytes int64

	for pass := 0; pass < 2 && c.used > target; pass++ {
		// Iterate from the back of the LRU list (least recently used).
		for e := c.lru.Back(); e != nil && c.used > target; {
			key := e.Value.(pieceKey)
			next := e.Prev() // Save the next element before potential removal.

			if pd, ok := c.pieces[key]; ok {
				skip := false
				if pass == 0 {
					pd.mu.RLock()
					skip = !pd.complete && pd.data != nil
					pd.mu.RUnlock()
				}

				if !skip {
					size := c.evictPieceLocked(key, pd)
					evictedBytes += size
					if size > 0 {
						evicted = append(evicted, key)
					}

					// Update torrent-specific memory usage.
					if torrentState, exists := c.torrents[key.hash]; exists {
						torrentState.mu.Lock()
						torrentState.pieceMemory -= size
						torrentState.mu.Unlock()
					}
				}
			}

			e = next
		}
	}

	c.logger.Debug("eviction completed",
		slog.Int64("target", target),
		slog.Int64("evicted", evictedBytes),
		slog.Int64("newUsed", c.used))

	return evicted
}

// evictPieceLocked drops a piece's data from memory and the LRU list and
// returns the number of bytes freed. It must be called with the client's mutex
// (Client.mu) held.
//
// The map entry is intentionally KEPT (data=nil, complete=false): Completion()
// must keep answering {Complete: false, Ok: true} for an evicted piece.
// Deleting the entry made Completion report Ok=false ("unknown"), and worse —
// anacrolix was never told anything changed, so its completion bitmap kept
// claiming the piece was complete: readers stalled reading nothing,
// DownloadPieces no-oped, and the ?stat preload gate lied to the frontend.
// Callers surface evictions to anacrolix via notifyEvicted.
//
// pd.data is normally guarded by pd.mu (see ReadAt/WriteAt). Eviction runs under
// Client.mu, so it additionally takes pd.mu (lock order Client.mu → pieceData.mu)
// before nulling the slice — otherwise a concurrent ReadAt/WriteAt could observe
// a torn slice header. Reading len(pd.data) here (rather than in the caller under
// Client.mu only) is what keeps that access race-free.
func (c *Client) evictPieceLocked(key pieceKey, pd *pieceData) int64 {
	pd.mu.Lock()
	var size int64
	if pd.data != nil {
		size = int64(len(pd.data))
		pd.data = nil
	}
	pd.complete = false
	pd.mu.Unlock()

	c.used -= size
	if pd.lruElem != nil {
		c.lru.Remove(pd.lruElem)
		pd.lruElem = nil
	}

	c.logger.Debug("evicted piece",
		slog.String("hash", key.hash.HexString()),
		slog.Int("piece", key.index))

	return size
}

// pieceImpl implements the storage.PieceImpl interface.
type pieceImpl struct {
	client *Client
	hash   metainfo.Hash
	index  int
	length int64
}

// Completion implements the storage.PieceImpl interface.
func (p *pieceImpl) Completion() storage.Completion {
	pd, err := p.getPieceData()
	if err != nil {
		return storage.Completion{}
	}

	pd.mu.RLock()
	defer pd.mu.RUnlock()

	return storage.Completion{
		Complete: pd.complete,
		Ok:       true,
	}
}

// MarkComplete implements the storage.PieceImpl interface.
func (p *pieceImpl) MarkComplete() error {
	pd, err := p.getPieceData()
	if err != nil {
		return err
	}

	pd.mu.Lock()
	defer pd.mu.Unlock()

	// Only mark as complete if we have the data in memory.
	if pd.data == nil {
		return errors.New("cannot mark incomplete piece as complete without data")
	}

	pd.complete = true

	return nil
}

// MarkNotComplete implements the storage.PieceImpl interface.
func (p *pieceImpl) MarkNotComplete() error {
	pd, err := p.getPieceData()
	if err != nil {
		// If the piece isn't available, it's already effectively not complete.
		if errors.Is(err, ErrPieceNotAvailable) {
			return nil
		}
		return err
	}

	pd.mu.Lock()
	defer pd.mu.Unlock()

	pd.complete = false

	return nil
}

// ReadAt implements the storage.PieceImpl interface.
func (p *pieceImpl) ReadAt(b []byte, off int64) (n int, err error) {
	pd := p.getOrCreatePieceData()

	pd.mu.RLock()

	// Check if piece data is available in memory.
	if pd.data == nil {
		pd.mu.RUnlock()
		return 0, ErrPieceNotAvailable
	}

	// Boundary checks.
	if off < 0 || off >= p.length {
		pd.mu.RUnlock()
		p.touchPiece()
		return 0, io.EOF
	}
	remaining := p.length - off
	if int64(len(b)) > remaining {
		b = b[:remaining]
		err = io.EOF
	}

	// Ensure we don't read beyond the actual data buffer.
	end := off + int64(len(b))
	if end > int64(len(pd.data)) {
		end = int64(len(pd.data))
		b = b[:end-off]
		if err == nil { // Don't overwrite a previous io.EOF
			err = io.EOF
		}
	}

	n = copy(b, pd.data[off:end])
	if n < len(b) && err == nil {
		err = io.EOF // Signal that not all requested bytes were returned.
	}

	pd.mu.RUnlock()
	p.touchPiece()

	return n, err
}

// SelfHash implements the storage.SelfHashing interface, computing the SHA1 hash
// of the piece data in memory.
func (p *pieceImpl) SelfHash() (metainfo.Hash, error) {
	p.client.mu.RLock()
	defer p.client.mu.RUnlock()

	key := pieceKey{hash: p.hash, index: p.index}
	pd, exists := p.client.pieces[key]
	if !exists {
		return metainfo.Hash{}, nil // No piece data, no hash.
	}

	pd.mu.RLock()
	defer pd.mu.RUnlock()

	if pd.data == nil {
		return metainfo.Hash{}, errors.New("piece data not in memory")
	}

	// Compute SHA1 hash.
	hash := sha1.Sum(pd.data)
	var result metainfo.Hash
	copy(result[:], hash[:])

	return result, nil
}

// WriteAt implements the storage.PieceImpl interface.
func (p *pieceImpl) WriteAt(b []byte, off int64) (n int, err error) {
	pd := p.getOrCreatePieceData()

	if err := p.client.allocatePiece(p.key(), pd); err != nil {
		return 0, err
	}

	pd.mu.Lock()

	// Boundary checks.
	if off < 0 || off > p.length {
		pd.mu.Unlock()
		return 0, errors.New("offset out of piece bounds")
	}
	if int64(len(b)) > p.length-off {
		pd.mu.Unlock()
		return 0, io.ErrShortWrite
	}
	if off+int64(len(b)) > int64(len(pd.data)) {
		pd.mu.Unlock()
		return 0, io.ErrShortWrite
	}

	copy(pd.data[off:], b)
	n = len(b)
	pd.mu.Unlock()

	p.touchPiece()

	return n, nil
}

// getOrCreatePieceData retrieves the pieceData for a piece, creating it if it doesn't exist.
// This ensures that piece metadata is tracked as soon as it's accessed.
func (p *pieceImpl) getOrCreatePieceData() *pieceData {
	p.client.mu.Lock()
	defer p.client.mu.Unlock()

	key := p.key()

	// Return the piece if it already exists.
	if pd, ok := p.client.pieces[key]; ok {
		return pd
	}

	// Create a new piece and add it to the tracking map. It joins the LRU
	// list only once data is allocated for it (allocatePiece) — data-less
	// entries have nothing to evict.
	pd := &pieceData{
		pieceSize: p.length,
	}
	p.client.pieces[key] = pd

	return pd
}

// getPieceData retrieves the pieceData for a piece only if it already exists.
func (p *pieceImpl) getPieceData() (*pieceData, error) {
	p.client.mu.Lock()
	defer p.client.mu.Unlock()

	key := p.key()

	if pd, ok := p.client.pieces[key]; ok {
		return pd, nil
	}

	return nil, ErrPieceNotAvailable
}

// key generates the unique pieceKey for the current piece.
func (p *pieceImpl) key() pieceKey {
	return pieceKey{hash: p.hash, index: p.index}
}

// touchPiece moves a piece to the front of the LRU list, marking it as
// recently used.
func (p *pieceImpl) touchPiece() {
	p.client.mu.Lock()
	defer p.client.mu.Unlock()

	if pd, ok := p.client.pieces[p.key()]; ok && pd.lruElem != nil {
		p.client.lru.MoveToFront(pd.lruElem)
	}
}
