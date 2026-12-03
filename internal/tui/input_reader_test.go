package tui

import (
	"io"
	"os"
	"testing"
	"time"
)

func TestInputReaderCloseUnblocksAndDoesNotStealSubsequentBytes(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()

	ir1 := NewInputReader(r)
	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 32)
		_, rerr := ir1.Read(buf)
		readDone <- rerr
	}()

	// Give the goroutine a moment to enter select/Read.
	time.Sleep(30 * time.Millisecond)
	ir1.Close()

	select {
	case rerr := <-readDone:
		if rerr != io.EOF {
			t.Fatalf("expected io.EOF after Close, got %v", rerr)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("InputReader.Read did not unblock promptly on Close")
	}

	// Write bytes AFTER ir1 closed; a fresh reader on the same FD must receive ALL bytes intact.
	want := "/status\n"
	if _, err := w.WriteString(want); err != nil {
		t.Fatal(err)
	}
	ir2 := NewInputReader(r)
	defer ir2.Close()
	buf := make([]byte, 32)
	n, err := ir2.Read(buf)
	if err != nil {
		t.Fatalf("second InputReader.Read failed: %v", err)
	}
	if got := string(buf[:n]); got != want {
		t.Fatalf("second reader got %q, want %q (bytes were stolen!)", got, want)
	}
}
