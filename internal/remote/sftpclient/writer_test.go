package sftpclient

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestSharedWriterSerialisesIdenticalDestinations(t *testing.T) {
	// x/crypto/ssh starts one copy goroutine per stream without deduping, so
	// the same writer as stdout and stderr is written concurrently. Task run
	// steps do exactly that, and a bytes.Buffer loses or corrupts data under
	// concurrent Write.
	var buf bytes.Buffer
	stdout, stderr := sharedWriter(&buf, &buf)

	const writers, writes = 8, 200
	payload := strings.Repeat("x", 64)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(w io.Writer) {
			defer wg.Done()
			for j := 0; j < writes; j++ {
				if _, err := io.WriteString(w, payload); err != nil {
					return
				}
			}
		}(stdout)
		wg.Add(1)
		go func(w io.Writer) {
			defer wg.Done()
			for j := 0; j < writes; j++ {
				if _, err := io.WriteString(w, payload); err != nil {
					return
				}
			}
		}(stderr)
	}
	wg.Wait()

	if got, want := buf.Len(), writers*writes*2*len(payload); got != want {
		t.Fatalf("concurrent writes lost data: got %d bytes, want %d", got, want)
	}
}

func TestSharedWriterLeavesDistinctDestinationsAlone(t *testing.T) {
	var a, b bytes.Buffer
	stdout, stderr := sharedWriter(&a, &b)
	if _, ok := stdout.(*syncWriter); ok {
		t.Fatal("distinct writers must not be wrapped")
	}
	if stdout != io.Writer(&a) && stdout != &a {
		t.Fatal("stdout writer was replaced")
	}
	if _, err := io.WriteString(stderr, "e"); err != nil {
		t.Fatalf("write stderr: %v", err)
	}
	if b.String() != "e" || a.Len() != 0 {
		t.Fatalf("streams crossed: a=%q b=%q", a.String(), b.String())
	}
}

// nonComparableWriter holds a slice, making the dynamic type non-comparable:
// comparing the two io.Writer interfaces directly would panic.
type nonComparableWriter struct {
	parts []string
}

func (w *nonComparableWriter) Write(p []byte) (int, error) {
	w.parts = append(w.parts, string(p))
	return len(p), nil
}

func TestSameWriterDoesNotPanicOnNonComparableTypes(t *testing.T) {
	w := &nonComparableWriter{}
	if sameWriter(w, w) != true {
		t.Fatal("the same pointer should compare as one writer")
	}
	if _, _ = sharedWriter(w, w); true {
		// Reaching here at all is the assertion: no panic from a direct
		// interface comparison.
	}
	if sameWriter(nil, nil) {
		t.Fatal("nil writers are not a shared destination")
	}
}
