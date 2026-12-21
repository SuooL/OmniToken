package model

import (
	"bufio"
	"errors"
	"io"
)

// DefaultMaxLogLineBytes caps how many bytes of a single log line a streaming
// parser buffers in memory (16 MiB). Lines exceeding this cap (e.g. giant
// base64 screenshots/tool outputs) are drained to their terminating '\n' and
// counted into Consumed without allocating the full line.
const DefaultMaxLogLineBytes = 16 << 20

// ParseResult is what every log parser returns for one incremental read
// (ADR-0004 offset protocol, ADR-0007 quota snapshots).
//
// Consumed counts only bytes belonging to complete lines: a trailing partial
// line stays unconsumed so the next scan re-reads it.
type ParseResult struct {
	Events   []Event
	Quotas   []QuotaSnapshot
	Consumed int64
	// TurnStartMS carries the in-flight turn's start across incremental reads
	// (ADR-0009). Committed with the offset, never ahead of it.
	TurnStartMS int64
}

// ReadBoundedLine reads up to and including the next '\n' from br.
//   - When the line fits within maxBytes and ends with '\n', it returns
//     (line, int64(len(line)), false, nil). The returned slice aliases br's
//     internal buffer when the line fits in a single buffer read, avoiding
//     per-line string allocations.
//   - When the line exceeds maxBytes and ends with '\n', it drains through '\n'
//     and returns (nil, totalBytes, true, nil) so callers advance Consumed
//     without OOMing.
//   - When EOF (or another read error) occurs before '\n', it returns
//     (nil, 0, overflow, err) so trailing partial lines stay unconsumed.
func ReadBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, int64, bool, error) {
	line, n, overflow, err := readBoundedLineInternal(br, maxBytes, false)
	return line, n, overflow, err
}

// ReadBoundedLineOrEOF behaves like ReadBoundedLine except that on io.EOF with
// non-empty unterminated bytes within maxBytes, it returns those final bytes so
// whole-file compressed streams (e.g. dsh .jsonl.zstd) do not drop an
// unterminated final record.
func ReadBoundedLineOrEOF(br *bufio.Reader, maxBytes int) ([]byte, int64, bool, error) {
	return readBoundedLineInternal(br, maxBytes, true)
}

func readBoundedLineInternal(br *bufio.Reader, maxBytes int, allowUnterminatedEOF bool) ([]byte, int64, bool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogLineBytes
	}
	frag, err := br.ReadSlice('\n')
	if err == nil {
		n := len(frag)
		if n > maxBytes {
			return nil, int64(n), true, nil
		}
		return frag, int64(n), false, nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		if allowUnterminatedEOF && errors.Is(err, io.EOF) && len(frag) > 0 {
			if len(frag) > maxBytes {
				return nil, int64(len(frag)), true, io.EOF
			}
			return frag, int64(len(frag)), false, io.EOF
		}
		return nil, 0, false, err
	}

	var buf []byte
	total := int64(len(frag))
	overflow := total > int64(maxBytes)
	if !overflow {
		buf = make([]byte, len(frag), min(maxBytes, max(len(frag)*2, 4096)))
		copy(buf, frag)
	}

	for {
		frag, err = br.ReadSlice('\n')
		total += int64(len(frag))
		if !overflow {
			if total > int64(maxBytes) {
				overflow = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if err == nil {
			if overflow {
				return nil, total, true, nil
			}
			return buf, total, false, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if allowUnterminatedEOF && errors.Is(err, io.EOF) && total > 0 {
				if overflow {
					return nil, total, true, io.EOF
				}
				return buf, total, false, io.EOF
			}
			return nil, 0, overflow, err
		}
	}
}
