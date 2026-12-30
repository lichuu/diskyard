package driver

import (
	"bytes"
	"testing"
)

func TestHeadTailBufferKeepsBothEnds(t *testing.T) {
	var b HeadTailBuffer
	_, _ = b.Write([]byte("first line\n"))
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for range 200 {
		_, _ = b.Write(chunk)
	}
	_, _ = b.Write([]byte("\nNumber of files: 3"))
	out := b.Bytes()
	if len(out) > 3*headTailPart+100 {
		t.Errorf("kept %d bytes", len(out))
	}
	if !bytes.HasPrefix(out, []byte("first line\n")) || !bytes.HasSuffix(out, []byte("Number of files: 3")) || !bytes.Contains(out, []byte("bytes left out]")) {
		t.Error("an end is missing")
	}
	var small HeadTailBuffer
	_, _ = small.Write([]byte("all of it"))
	if string(small.Bytes()) != "all of it" {
		t.Errorf("small output = %q", small.Bytes())
	}
}
