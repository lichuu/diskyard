package driver

import (
	"bytes"
	"fmt"
)

// headTailPart is how much a HeadTailBuffer keeps of each end.
const headTailPart = 512 << 10

// HeadTailBuffer keeps the start and the end of a command's output, which has
// no limit of its own. Totals and errors come last.
type HeadTailBuffer struct {
	head, tail []byte
	dropped    int
}

func (b *HeadTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := headTailPart - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > 2*headTailPart {
		cut := len(b.tail) - headTailPart
		b.dropped += cut
		b.tail = append(b.tail[:0], b.tail[cut:]...)
	}
	return n, nil
}

func (b *HeadTailBuffer) Bytes() []byte {
	out := bytes.Clone(b.head)
	if b.dropped > 0 {
		out = fmt.Appendf(out, "\n[%d bytes left out]\n", b.dropped)
	}
	return append(out, b.tail...)
}
