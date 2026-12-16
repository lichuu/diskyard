package jobs

import (
	"bytes"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestHeadTailBufferKeepsBothEnds(t *testing.T) {
	var b headTailBuffer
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
	var small headTailBuffer
	_, _ = small.Write([]byte("all of it"))
	if string(small.Bytes()) != "all of it" {
		t.Errorf("small output = %q", small.Bytes())
	}
}

func TestPingErrorHoldsNoAddress(t *testing.T) {
	err := withoutAddress(&url.Error{Op: "Post", URL: "https://hc.example/uuid-1234", Err: errors.New("refused")})
	if strings.Contains(err.Error(), "uuid-1234") {
		t.Error(err)
	}
}
