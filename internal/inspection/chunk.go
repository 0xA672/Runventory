package inspection

import (
	"bufio"
	"errors"
	"io"
)

// Chunk is a byte range of a log that starts on a line boundary.
type Chunk struct {
	// Offset is the byte offset where the chunk's first line starts.
	Offset int64
	// Length is the chunk's size in bytes.
	Length int64
	// FirstLine is the 1-based line number of the line at Offset.
	FirstLine int
}

// SplitChunks divides size bytes into at most parts line-aligned ranges.
//
// Matching is per line, so a chunk may only begin where a line begins, and the
// merged output keeps serial line numbers only if each chunk knows the number of
// its first line. One sequential pass establishes both, which is what makes a
// chunked scan cost one extra read rather than one extra full match pass: the
// pass is newline counting and nothing else.
func SplitChunks(r io.ReaderAt, size int64, parts int) ([]Chunk, error) {
	if parts < 1 {
		parts = 1
	}
	if size <= 0 {
		return []Chunk{{FirstLine: 1}}, nil
	}
	step := size / int64(parts)
	if step <= 0 {
		step = 1
	}
	chunks := []Chunk{{FirstLine: 1}}
	br := bufio.NewReaderSize(io.NewSectionReader(r, 0, size), 256<<10)
	var (
		offset int64
		lines  int
		next   = step
	)
	for {
		segment, err := br.ReadSlice('\n')
		offset += int64(len(segment))
		switch {
		case err == nil:
			lines++
		case errors.Is(err, bufio.ErrBufferFull):
			// Still inside a line: this offset is not a boundary.
			continue
		case errors.Is(err, io.EOF):
			// A final line without a delimiter: no boundary after it either.
		default:
			return nil, err
		}
		if err != nil {
			break
		}
		if offset >= next && len(chunks) < parts && offset > chunks[len(chunks)-1].Offset {
			chunks = append(chunks, Chunk{Offset: offset, FirstLine: lines + 1})
			next += step
		}
	}
	for i := range chunks {
		end := size
		if i+1 < len(chunks) {
			end = chunks[i+1].Offset
		}
		chunks[i].Length = end - chunks[i].Offset
	}
	return chunks, nil
}
