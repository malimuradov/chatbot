package bundle

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"unsafe"
)

// Sentinel errors keep the reader's failures typed and inspectable.
var (
	ErrSchema      = errors.New("bundle schema error")
	ErrUnsupported = errors.New("unsupported bundle version")
	ErrCorrupt     = errors.New("corrupt bundle")
)

const (
	magic        = "REAB"
	preludeSize  = 12
	sectionAlign = 8
	schemaV1     = 1
)

// Bundle is a loaded, validated REAB file. All section views alias Raw; do not
// mutate them.
type Bundle struct {
	Path     string
	Raw      []byte
	Manifest *Manifest

	sections map[string]SectionInfo
	docsByID map[string]*Doc

	Texts       []byte
	Embeddings  []float32
	bm25Terms   []byte
	bm25Dict    []byte
	bm25Post    []byte
	bm25DocLen  []byte
}

// Load reads and validates a bundle file.
func Load(path string) (*Bundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read bundle: %w", err)
	}
	b, err := LoadBytes(raw)
	if err != nil {
		return nil, err
	}
	b.Path = path
	return b, nil
}

// LoadBytes parses a bundle already in memory.
func LoadBytes(raw []byte) (*Bundle, error) {
	if len(raw) < preludeSize {
		return nil, fmt.Errorf("%w: file smaller than preamble", ErrCorrupt)
	}
	if string(raw[0:4]) != magic {
		return nil, fmt.Errorf("%w: bad magic %q", ErrSchema, raw[0:4])
	}
	version := binary.LittleEndian.Uint16(raw[4:6])
	flags := binary.LittleEndian.Uint16(raw[6:8])
	headerLen := int(binary.LittleEndian.Uint32(raw[8:12]))
	if version > schemaV1 {
		return nil, fmt.Errorf("%w: bundle schema %d (this binary supports %d)", ErrUnsupported, version, schemaV1)
	}
	if version != schemaV1 {
		return nil, fmt.Errorf("%w: bundle schema %d", ErrUnsupported, version)
	}
	if flags&1 == 0 {
		return nil, fmt.Errorf("%w: sections not marked aligned", ErrSchema)
	}
	if headerLen <= 0 || preludeSize+headerLen > len(raw) {
		return nil, fmt.Errorf("%w: manifest length %d out of range", ErrCorrupt, headerLen)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw[preludeSize:preludeSize+headerLen], &manifest); err != nil {
		return nil, fmt.Errorf("%w: manifest json: %v", ErrCorrupt, err)
	}
	if manifest.SchemaVersion != schemaV1 {
		return nil, fmt.Errorf("%w: manifest schema_version=%d", ErrSchema, manifest.SchemaVersion)
	}
	if manifest.Format != "reab" {
		return nil, fmt.Errorf("%w: format %q", ErrSchema, manifest.Format)
	}

	b := &Bundle{
		Raw:       raw,
		Manifest:  &manifest,
		sections:  make(map[string]SectionInfo, len(manifest.Sections)),
		docsByID:  make(map[string]*Doc, len(manifest.Docs)),
	}

	spans := make([][2]int64, 0, len(manifest.Sections))
	for _, sec := range manifest.Sections {
		if sec.Name == "" {
			return nil, fmt.Errorf("%w: unnamed section", ErrSchema)
		}
		if sec.Offset < 0 || sec.Length < 0 {
			return nil, fmt.Errorf("%w: section %s negative range", ErrCorrupt, sec.Name)
		}
		if sec.Offset%sectionAlign != 0 {
			return nil, fmt.Errorf("%w: section %s not 8-byte aligned", ErrCorrupt, sec.Name)
		}
		if sec.Offset+sec.Length > int64(len(raw)) || sec.Offset < int64(preludeSize+headerLen) {
			return nil, fmt.Errorf("%w: section %s out of bounds", ErrCorrupt, sec.Name)
		}
		if _, dup := b.sections[sec.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate section %s", ErrSchema, sec.Name)
		}
		b.sections[sec.Name] = sec
		spans = append(spans, [2]int64{sec.Offset, sec.Offset + sec.Length})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	for i := 1; i < len(spans); i++ {
		if spans[i][0] < spans[i-1][1] {
			return nil, fmt.Errorf("%w: overlapping sections", ErrCorrupt)
		}
	}

	get := func(name string) ([]byte, error) {
		sec, ok := b.sections[name]
		if !ok {
			return nil, fmt.Errorf("%w: missing section %q", ErrSchema, name)
		}
		return raw[sec.Offset : sec.Offset+sec.Length], nil
	}
	var err error
	if b.Texts, err = get("texts"); err != nil {
		return nil, err
	}
	emb, err := get(manifest.Retrieval.Vector.Section)
	if err != nil {
		return nil, err
	}
	if b.Embeddings, err = viewF32(emb); err != nil {
		return nil, err
	}
	if b.bm25Terms, err = get(manifest.Retrieval.BM25.Sections.Terms); err != nil {
		return nil, err
	}
	if b.bm25Dict, err = get(manifest.Retrieval.BM25.Sections.Dict); err != nil {
		return nil, err
	}
	if b.bm25Post, err = get(manifest.Retrieval.BM25.Sections.Postings); err != nil {
		return nil, err
	}
	if b.bm25DocLen, err = get(manifest.Retrieval.BM25.Sections.DocLen); err != nil {
		return nil, err
	}

	if err := b.validate(); err != nil {
		return nil, err
	}
	return b, nil
}

func viewF32(buf []byte) ([]float32, error) {
	if len(buf)%4 != 0 {
		return nil, fmt.Errorf("%w: embedding section not a multiple of 4", ErrCorrupt)
	}
	n := len(buf) / 4
	if n == 0 {
		return nil, nil
	}
	if uintptr(unsafe.Pointer(&buf[0]))%4 == 0 {
		return unsafe.Slice((*float32)(unsafe.Pointer(&buf[0])), n), nil
	}
	out := make([]float32, n)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return out, nil
}

func (b *Bundle) validate() error {
	m := b.Manifest
	vec := m.Retrieval.Vector
	if vec.Dim <= 0 {
		return fmt.Errorf("%w: embedding dim %d", ErrSchema, vec.Dim)
	}
	if vec.Dtype != "" && vec.Dtype != "f32" {
		return fmt.Errorf("%w: embedding dtype %q", ErrUnsupported, vec.Dtype)
	}
	if vec.Count != len(m.Chunks) {
		return fmt.Errorf("%w: vector count %d != chunk count %d", ErrCorrupt, vec.Count, len(m.Chunks))
	}
	if len(b.Embeddings) != vec.Count*vec.Dim {
		return fmt.Errorf("%w: embeddings length %d != %d*%d", ErrCorrupt, len(b.Embeddings), vec.Count, vec.Dim)
	}
	bm := m.Retrieval.BM25
	if len(b.bm25Dict) != bm.DictCount*16 {
		return fmt.Errorf("%w: bm25 dict length %d != %d*16", ErrCorrupt, len(b.bm25Dict), bm.DictCount)
	}
	if len(b.bm25Post) != bm.PostingsCount*8 {
		return fmt.Errorf("%w: bm25 postings length %d != %d*8", ErrCorrupt, len(b.bm25Post), bm.PostingsCount)
	}
	if len(b.bm25DocLen) != len(m.Chunks)*4 {
		return fmt.Errorf("%w: bm25 doc_len length %d != %d*4", ErrCorrupt, len(b.bm25DocLen), len(m.Chunks))
	}
	if bm.DocCount != 0 && bm.DocCount != len(m.Chunks) {
		return fmt.Errorf("%w: bm25 doc_count %d != %d", ErrCorrupt, bm.DocCount, len(m.Chunks))
	}

	docIDs := make(map[string]struct{}, len(m.Docs))
	for i := range m.Docs {
		doc := &m.Docs[i]
		if doc.ID == "" {
			return fmt.Errorf("%w: empty doc id", ErrSchema)
		}
		if _, dup := docIDs[doc.ID]; dup {
			return fmt.Errorf("%w: duplicate doc id %q", ErrSchema, doc.ID)
		}
		docIDs[doc.ID] = struct{}{}
		b.docsByID[doc.ID] = doc
	}

	chunkIDs := make(map[string]struct{}, len(m.Chunks))
	textsLen := int64(len(b.Texts))
	for i := range m.Chunks {
		c := &m.Chunks[i]
		if c.ID == "" {
			return fmt.Errorf("%w: empty chunk id at %d", ErrSchema, i)
		}
		if _, dup := chunkIDs[c.ID]; dup {
			return fmt.Errorf("%w: duplicate chunk id %q", ErrSchema, c.ID)
		}
		chunkIDs[c.ID] = struct{}{}
		if _, ok := docIDs[c.DocID]; !ok {
			return fmt.Errorf("%w: chunk %q references unknown doc %q", ErrSchema, c.ID, c.DocID)
		}
		off, l := int64(c.Text.Off), int64(c.Text.Len)
		if off < 0 || l < 0 || off+l > textsLen {
			return fmt.Errorf("%w: chunk %q text out of bounds", ErrCorrupt, c.ID)
		}
		if c.Tokens < 0 {
			return fmt.Errorf("%w: chunk %q negative tokens", ErrSchema, c.ID)
		}
	}
	if err := b.validateFlows(); err != nil {
		return err
	}
	if len(m.Languages) == 0 {
		return fmt.Errorf("%w: no languages", ErrSchema)
	}
	return nil
}

func (b *Bundle) validateFlows() error {
	langs := b.Manifest.Languages
	for fi := range b.Manifest.Flows {
		f := &b.Manifest.Flows[fi]
		if f.ID == "" {
			return fmt.Errorf("%w: flow %d without id", ErrSchema, fi)
		}
		ids := make(map[string]struct{}, len(f.Nodes))
		for ni := range f.Nodes {
			n := &f.Nodes[ni]
			if n.ID == "" {
				return fmt.Errorf("%w: flow %q node %d without id", ErrSchema, f.ID, ni)
			}
			if _, dup := ids[n.ID]; dup {
				return fmt.Errorf("%w: flow %q duplicate node %q", ErrSchema, f.ID, n.ID)
			}
			ids[n.ID] = struct{}{}
			switch n.Type {
			case "info", "answer", "question", "kb_lookup", "handoff", "end":
			default:
				return fmt.Errorf("%w: flow %q node %q bad type %q", ErrSchema, f.ID, n.ID, n.Type)
			}
			if n.Type == "question" && len(n.Options) == 0 {
				return fmt.Errorf("%w: flow %q question %q has no options", ErrSchema, f.ID, n.ID)
			}
			if _, ok := n.Text[b.Manifest.DefaultLanguage]; !ok && len(langs) > 0 {
				if _, ok := n.Text[langs[0]]; !ok {
					return fmt.Errorf("%w: flow %q node %q missing default text", ErrSchema, f.ID, n.ID)
				}
			}
		}
		if _, ok := ids[f.Start]; !ok {
			return fmt.Errorf("%w: flow %q start %q missing", ErrSchema, f.ID, f.Start)
		}
		for ni := range f.Nodes {
			n := &f.Nodes[ni]
			if n.Next != "" {
				if _, ok := ids[n.Next]; !ok {
					return fmt.Errorf("%w: flow %q node %q next %q missing", ErrSchema, f.ID, n.ID, n.Next)
				}
			}
			for _, opt := range n.Options {
				if _, ok := ids[opt.Next]; !ok {
					return fmt.Errorf("%w: flow %q node %q option %q next %q missing", ErrSchema, f.ID, n.ID, opt.ID, opt.Next)
				}
			}
			if n.FreeText != "" && n.FreeText != "kb" && n.FreeText != "handoff" {
				if _, ok := ids[n.FreeText]; !ok {
					return fmt.Errorf("%w: flow %q node %q free_text %q missing", ErrSchema, f.ID, n.ID, n.FreeText)
				}
			}
		}
	}
	return nil
}

// ChunkText copies a chunk's text.
func (b *Bundle) ChunkText(c *Chunk) string {
	return string(b.Texts[c.Text.Off : c.Text.Off+c.Text.Len])
}

// ChunkBytes returns a zero-copy view of a chunk's text.
func (b *Bundle) ChunkBytes(c *Chunk) []byte {
	return b.Texts[c.Text.Off : c.Text.Off+c.Text.Len]
}

// Doc returns the document for a chunk or nil.
func (b *Bundle) Doc(id string) *Doc { return b.docsByID[id] }

// DocTitle returns the title, falling back to the id.
func (b *Bundle) DocTitle(id string) string {
	if d, ok := b.docsByID[id]; ok && d.Title != "" {
		return d.Title
	}
	return id
}

// Section returns a raw section view.
func (b *Bundle) Section(name string) ([]byte, bool) {
	sec, ok := b.sections[name]
	if !ok {
		return nil, false
	}
	return b.Raw[sec.Offset : sec.Offset+sec.Length], true
}

// Embedding returns the vector for chunk index i (no copy).
func (b *Bundle) Embedding(i int) []float32 {
	d := b.Manifest.Retrieval.Vector.Dim
	return b.Embeddings[i*d : (i+1)*d]
}

// Flow returns a flow by id, or nil.
func (b *Bundle) Flow(id string) *Flow {
	for i := range b.Manifest.Flows {
		if b.Manifest.Flows[i].ID == id {
			return &b.Manifest.Flows[i]
		}
	}
	return nil
}

// Verify recomputes every section digest (used by tests and tooling; not on
// the hot load path).
func (b *Bundle) Verify() error {
	for _, sec := range b.sections {
		sum := sha256.Sum256(b.Raw[sec.Offset : sec.Offset+sec.Length])
		if got := hex.EncodeToString(sum[:]); got != sec.SHA256 {
			return fmt.Errorf("%w: section %s digest mismatch", ErrCorrupt, sec.Name)
		}
	}
	return nil
}

// ValidateDeep checks the BM25 dictionary ordering and posting bounds.
func (b *Bundle) ValidateDeep() error {
	bm := b.Manifest.Retrieval.BM25
	var prev []byte
	for i := 0; i < bm.DictCount; i++ {
		off, termLen, postOff, df := readDictEntry(b.bm25Dict[i*16:])
		if int(off)+int(termLen) > len(b.bm25Terms) {
			return fmt.Errorf("%w: dict entry %d term out of bounds", ErrCorrupt, i)
		}
		term := b.bm25Terms[off : off+termLen]
		if prev != nil && string(term) <= string(prev) {
			return fmt.Errorf("%w: dictionary not strictly sorted at %q", ErrCorrupt, term)
		}
		prev = term
		if int(postOff)+int(df) > bm.PostingsCount {
			return fmt.Errorf("%w: dict entry %d postings out of bounds", ErrCorrupt, i)
		}
		for j := 0; j < int(df); j++ {
			docID := binary.LittleEndian.Uint32(b.bm25Post[(int(postOff)+j)*8:])
			if int(docID) >= len(b.Manifest.Chunks) {
				return fmt.Errorf("%w: posting for %q references chunk %d", ErrCorrupt, term, docID)
			}
		}
	}
	return nil
}

func readDictEntry(raw []byte) (off, termLen, postOff, df uint32) {
	return binary.LittleEndian.Uint32(raw[0:4]),
		binary.LittleEndian.Uint32(raw[4:8]),
		binary.LittleEndian.Uint32(raw[8:12]),
		binary.LittleEndian.Uint32(raw[12:16])
}
