package bundle

import (
	"bytes"
	"encoding/binary"
)

// BM25Lookup binary-searches the term dictionary. It returns the posting range
// start (in records) and document frequency. No allocation happens.
func (b *Bundle) BM25Lookup(term []byte) (postOff, df int, ok bool) {
	dict := b.bm25Dict
	lo, hi := 0, len(dict)/16
	for lo < hi {
		mid := (lo + hi) / 2
		entry := dict[mid*16:]
		off := int(binary.LittleEndian.Uint32(entry[0:4]))
		termLen := int(binary.LittleEndian.Uint32(entry[4:8]))
		if off < 0 || termLen < 0 || off+termLen > len(b.bm25Terms) {
			return 0, 0, false
		}
		cmp := bytes.Compare(b.bm25Terms[off:off+termLen], term)
		switch {
		case cmp < 0:
			lo = mid + 1
		case cmp > 0:
			hi = mid
		default:
			return int(binary.LittleEndian.Uint32(entry[8:12])), int(binary.LittleEndian.Uint32(entry[12:16])), true
		}
	}
	return 0, 0, false
}

// BM25Posting returns the chunk id and term frequency at a posting record.
func (b *Bundle) BM25Posting(index int) (chunkID, tf uint32) {
	raw := b.bm25Post[index*8:]
	return binary.LittleEndian.Uint32(raw[0:4]), binary.LittleEndian.Uint32(raw[4:8])
}

// BM25DocLen returns the token length of chunk i.
func (b *Bundle) BM25DocLen(i int) uint32 {
	return binary.LittleEndian.Uint32(b.bm25DocLen[i*4:])
}

// EmbeddingDim returns the vector dimension.
func (b *Bundle) EmbeddingDim() int { return b.Manifest.Retrieval.Vector.Dim }

// NumChunks returns the number of chunks (== embedding rows == BM25 docs).
func (b *Bundle) NumChunks() int { return len(b.Manifest.Chunks) }
