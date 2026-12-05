package erasure

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

const (
	// DefaultChunkSize is the default maximum keys per manifest chunk.
	DefaultChunkSize = 1000
	// MaxAllowedChunkSize caps manifest chunk size at 10,000 keys per #926.
	MaxAllowedChunkSize = 10000
)

// NormalizeChunkSize clamps size into [1, MaxAllowedChunkSize], defaulting to
// DefaultChunkSize when <= 0.
func NormalizeChunkSize(size int) int {
	if size <= 0 {
		return DefaultChunkSize
	}
	if size > MaxAllowedChunkSize {
		return MaxAllowedChunkSize
	}
	return size
}

// ChunkSlice splits items into bounded chunks of at most chunkSize elements.
func ChunkSlice[T any](items []T, chunkSize int) [][]T {
	size := NormalizeChunkSize(chunkSize)
	if len(items) == 0 {
		return nil
	}
	out := make([][]T, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		out = append(out, items[start:end])
	}
	return out
}

// ChunkDigest computes the deterministic SHA-256 hex digest of one chunk.
func ChunkDigest(storeKind string, chunkSeq int64, payload json.RawMessage) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "chunk:v1\x00%s\x00%d\x00", storeKind, chunkSeq)
	h.Write(payload)
	return hex.EncodeToString(h.Sum(nil))
}

// InventoryDigest computes the deterministic SHA-256 hex digest over all
// frozen manifest chunks of a request. Approval is strictly bound to this value.
func InventoryDigest(chunks []ManifestChunk) string {
	sorted := make([]ManifestChunk, len(chunks))
	copy(sorted, chunks)
	sort.Slice(sorted, func(i, j int) bool {
		if oi, oj := StoreOrder(sorted[i].StoreKind), StoreOrder(sorted[j].StoreKind); oi != oj {
			return oi < oj
		}
		return sorted[i].ChunkSeq < sorted[j].ChunkSeq
	})
	h := sha256.New()
	h.Write([]byte("inventory:v1\n"))
	for _, c := range sorted {
		_, _ = fmt.Fprintf(h, "%s:%d:%s\n", c.StoreKind, c.ChunkSeq, c.ChunkDigest)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// StoreOrder returns the canonical purge order for storeKind:
// bucket (0) -> search (1) -> memoryStore (2) -> db (3).
func StoreOrder(storeKind string) int {
	switch storeKind {
	case StoreBucket:
		return 0
	case StoreSearch:
		return 1
	case StoreMemoryStore:
		return 2
	case StoreDB:
		return 3
	default:
		return 99
	}
}
