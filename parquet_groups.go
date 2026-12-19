package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"time"

	"github.com/apache/arrow-go/v18/parquet/metadata"
)

// A physical archive may contain many individually searchable row groups.
// Old files have one group and keep their original indexes directly on part.
type groupSummary struct {
	Summary                       fileSummary
	Start, End                    time.Time
	Rows                          int
	RawBytes, PayloadBytes        int64
	Trigrams, Logs, Traces, Users bloom
}

func (g groupSummary) matches(sel selection, from, to time.Time) bool {
	return !g.End.Before(from) && (to.IsZero() || g.Start.Before(to)) &&
		g.Summary.maySample(sel.sourceID, "", true) &&
		(sel.logID == "" || g.Logs.mayHave(sel.logID)) &&
		(sel.trace == "" || g.Traces.mayHave(sel.trace)) &&
		(sel.userID == "" || g.Users.mayHave(sel.userID)) &&
		g.Trigrams.mayContain(sel.keyword)
}

func (p *part) selectGroups(sel selection, from, to time.Time) bool {
	if len(p.Groups) == 0 {
		return true
	}
	var ids []int
	for i, g := range p.Groups {
		if g.matches(sel, from, to) {
			ids = append(ids, i)
		}
	}
	if len(ids) == 0 {
		return false
	}
	if len(ids) != len(p.Groups) {
		p.selected = ids
	}
	return true
}

func (p part) includesBlock(b columnBlock, columns map[string]bool) bool {
	if b.Column == "" && !b.GroupTrailer {
		return true
	}
	if b.Column != "" && len(columns) > 0 && !columns[b.Column] {
		return false
	}
	if len(p.selected) == 0 {
		return true
	}
	_, found := slices.BinarySearch(p.selected, b.Group)
	return found
}
func (p part) promoted() bool { return len(p.Users) > 0 || len(p.Groups) > 0 }
func (p part) payloadBytes() int64 {
	if len(p.selected) == 0 {
		return p.totalBytes() - p.Bytes
	}
	var n int64
	for _, id := range p.selected {
		n += p.Groups[id].PayloadBytes
	}
	return n
}

// Only ordinary, unencrypted PAR1 files created by our bounded writer are
// assembled. Page contents and compression are preserved byte for byte.
func readFooter(f *os.File) (*metadata.FileMetaData, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := info.Size()
	var trailer [8]byte
	if size < 12 {
		return nil, 0, errors.New("Parquet file too short")
	}
	if _, err = f.ReadAt(trailer[:], size-8); err != nil {
		return nil, 0, err
	}
	n := int64(binary.LittleEndian.Uint32(trailer[:4]))
	start := size - 8 - n
	if string(trailer[4:]) != "PAR1" || start < 4 || n == 0 || n > 32<<20 {
		return nil, 0, errors.New("invalid Parquet footer")
	}
	data := make([]byte, n)
	if _, err = f.ReadAt(data, start); err != nil {
		return nil, 0, err
	}
	md, err := metadata.NewFileMetaData(data, nil)
	if err != nil {
		return nil, 0, err
	}
	return md, start, nil
}

func writeFooter(ctx context.Context, f *os.File, md *metadata.FileMetaData) error {
	data, err := md.Serialize(ctx)
	if err != nil {
		return err
	}
	if len(data) > 32<<20 {
		return errors.New("Parquet footer exceeds bound")
	}
	trailer := binary.LittleEndian.AppendUint32(nil, uint32(len(data)))
	trailer = append(trailer, "PAR1"...)
	if _, err = f.Write(data); err != nil {
		return err
	}
	_, err = f.Write(trailer)
	return err
}

// A request-private footer excludes unrelated groups. This lets the sparse
// cache omit whole groups even for predicates the engine cannot push down.
func selectFooter(ctx context.Context, f *os.File, p part) error {
	md, start, err := readFooter(f)
	if err != nil {
		return err
	}
	if md.NumRowGroups() != len(p.Groups) {
		return errors.New("Parquet group count differs from catalog")
	}
	selected, err := md.Subset(p.selected)
	if err != nil {
		return err
	}
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		return err
	}
	if err = f.Truncate(start); err != nil {
		return err
	}
	return writeFooter(ctx, f, selected)
}

type groupWriter struct {
	out      *os.File
	metadata *metadata.FileMetaData
}

// Each temporary fragment has exactly one row group. Concatenate the
// independent page streams, then emit a standard footer with rebased offsets.
func (w *groupWriter) add(path string, rows int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	md, start, err := readFooter(f)
	if err != nil {
		return err
	}
	if md.NumRowGroups() != 1 || md.NumRows != int64(rows) {
		return errors.New("unexpected Parquet fragment layout")
	}
	if w.metadata == nil {
		if _, err = w.out.WriteString("PAR1"); err != nil {
			return err
		}
	}
	offset, err := w.out.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	delta := offset - 4
	rg := md.RowGroups[0]
	shift := func(pointer *int64) {
		if pointer != nil && *pointer > 0 {
			*pointer += delta
		}
	}
	shift(rg.FileOffset)
	// Unencrypted row groups do not need encryption ordinals.
	rg.Ordinal = nil
	for _, chunk := range rg.Columns {
		if chunk.MetaData == nil || chunk.FilePath != nil || chunk.CryptoMetadata != nil {
			return errors.New("unsupported Parquet fragment")
		}
		shift(&chunk.FileOffset)
		shift(&chunk.MetaData.DataPageOffset)
		shift(chunk.MetaData.DictionaryPageOffset)
		shift(chunk.MetaData.IndexPageOffset)
		shift(chunk.MetaData.BloomFilterOffset)
		// Offset indexes contain absolute page offsets of their own. Do
		// not advertise them after relocation. Row-group statistics remain.
		chunk.OffsetIndexOffset, chunk.OffsetIndexLength = nil, nil
		chunk.ColumnIndexOffset, chunk.ColumnIndexLength = nil, nil
	}
	if w.metadata == nil {
		w.metadata = md
	} else if err = w.metadata.AppendRowGroups(md); err != nil {
		return err
	}
	_, err = io.CopyN(w.out, io.NewSectionReader(f, 4, start-4), start-4)
	return err
}
