package driver

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A disk that stopped answering holds one thread, however often it is asked.
func TestOneQuestionAboutADiskAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q questions
		var asked atomic.Int32
		hangs := make(chan int64)
		look := func() int64 { asked.Add(1); return <-hangs }
		for range 50 {
			if got := q.ask("/mnt/failing", look, time.Second); got != 0 {
				t.Fatalf("an answer from nowhere: %d", got)
			}
		}
		if got := q.ask("/mnt/good", func() int64 { return 7 }, time.Second); got != 7 {
			t.Errorf("another disk: %d", got)
		}
		if n := asked.Load(); n != 1 {
			t.Errorf("the disk was asked %d times", n)
		}
		// It answers again: whoever waits gets the answer, the next one asks anew.
		go func() { time.Sleep(time.Second / 2); hangs <- 5 }()
		if got := q.ask("/mnt/failing", look, time.Second); got != 5 || asked.Load() != 1 {
			t.Errorf("the answer that came: %d after %d questions", got, asked.Load())
		}
		go func() { hangs <- 6 }()
		if got := q.ask("/mnt/failing", look, time.Second); got != 6 || asked.Load() != 2 {
			t.Errorf("the next question: %d after %d questions", got, asked.Load())
		}
	})
}
