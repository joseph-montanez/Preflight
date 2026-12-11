package sftpclient

import (
	"io"
	"reflect"
	"sync"
)

// syncWriter serialises writes to a shared destination.
//
// x/crypto/ssh starts one copy goroutine per stream and does not dedupe
// writers, so passing the same io.Writer as both session.Stdout and
// session.Stderr makes two goroutines write it concurrently. A bytes.Buffer
// (and most writers) are not safe under concurrent Write: output can be
// truncated, reordered, or lost, and the race detector flags it. Task run
// steps do exactly that — the runner streams stdout and stderr to one
// writer — so the transport has to serialise.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// sameWriter reports whether a and b are the same destination.
//
// The comparison is done on reflect pointers rather than `a == b` because
// comparing two io.Writer interfaces panics when the dynamic type is not
// comparable (a struct containing a func or a slice, for example). A false
// negative only costs an extra locked writer; it can never lose output.
func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Kind() != reflect.Pointer || vb.Kind() != reflect.Pointer {
		return false
	}
	return va.Type() == vb.Type() && va.Pointer() == vb.Pointer()
}

// sharedWriter returns the writers to attach to a session's stdout and
// stderr. When both streams go to the same destination it returns one
// serialising wrapper twice, so concurrent copy goroutines cannot corrupt
// the output.
func sharedWriter(stdout, stderr io.Writer) (io.Writer, io.Writer) {
	if sameWriter(stdout, stderr) {
		locked := &syncWriter{w: stdout}
		return locked, locked
	}
	return stdout, stderr
}
