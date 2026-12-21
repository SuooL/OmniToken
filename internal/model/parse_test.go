package model

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestReadBoundedLineSkipsOversizedLineAndPreservesPartialEOF(t *testing.T) {
	line1 := []byte("first\n")
	oversized := append(bytes.Repeat([]byte("x"), 256), '\n')
	line3 := []byte("third\n")
	partial := []byte("unterminated-tail")

	var stream bytes.Buffer
	stream.Write(line1)
	stream.Write(oversized)
	stream.Write(line3)
	stream.Write(partial)

	br := bufio.NewReaderSize(&stream, 64)
	const maxBytes = 100

	got1, n1, over1, err := ReadBoundedLine(br, maxBytes)
	if err != nil || over1 || string(got1) != "first\n" || n1 != int64(len(line1)) {
		t.Fatalf("line1: got=%q n=%d over=%v err=%v", got1, n1, over1, err)
	}

	got2, n2, over2, err := ReadBoundedLine(br, maxBytes)
	if err != nil || !over2 || got2 != nil || n2 != int64(len(oversized)) {
		t.Fatalf("oversized line2: gotLen=%d n=%d (want %d) over=%v (want true) err=%v", len(got2), n2, len(oversized), over2, err)
	}

	got3, n3, over3, err := ReadBoundedLine(br, maxBytes)
	if err != nil || over3 || string(got3) != "third\n" || n3 != int64(len(line3)) {
		t.Fatalf("line3: got=%q n=%d over=%v err=%v", got3, n3, over3, err)
	}

	got4, n4, _, err := ReadBoundedLine(br, maxBytes)
	if !errors.Is(err, io.EOF) || got4 != nil || n4 != 0 {
		t.Fatalf("partial EOF: got=%q n=%d err=%v, want nil/0/EOF", got4, n4, err)
	}
}
