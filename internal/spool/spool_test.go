package spool

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
)

func TestSpool(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 1000)
	cases := []struct {
		name     string
		hint     int64
		mem      int64
		inMemory bool
	}{{"memory", int64(len(data)), 1 << 20, true}, {"file", int64(len(data)), 100, false}, {"file, no size hint", -1, 100, false}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := New(bytes.NewReader(data), tc.hint, tc.mem, 1<<20, dir)
			if err != nil {
				t.Fatal(err)
			}
			if s.InMemory() != tc.inMemory || s.Size() != int64(len(data)) {
				t.Fatalf("InMemory=%v Size=%d", s.InMemory(), s.Size())
			}
			for i := 0; i < 2; i++ {
				got, err := io.ReadAll(s.Open())
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("replay %d differs (err %v)", i, err)
				}
			}
			if got, _ := io.ReadAll(s.Section(95, 10)); string(got) != "5678901234" {
				t.Errorf("Section %q", got)
			}
			p := make([]byte, 3)
			if n, err := s.ReadAt(p, 9998); n != 2 || err != io.EOF || string(p[:2]) != "89" {
				t.Errorf("ReadAt at the end: %d %v %q", n, err, p[:n])
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if ents, _ := os.ReadDir(dir); len(ents) != 0 {
				t.Fatalf("temp file left: %v", ents)
			}
		})
	}
}

func TestSpoolTooLarge(t *testing.T) {
	dir := t.TempDir()
	for _, mem := range []int64{10, 1 << 20} {
		_, err := New(bytes.NewReader(make([]byte, 5000)), -1, mem, 4000, dir)
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("mem=%d: err = %v, want ErrTooLarge", mem, err)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("temp file left: %v", ents)
	}
}
