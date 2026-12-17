package browser

import (
	"sync/atomic"
	"testing"
	"time"
)

// fakeChrome exits when exit is closed; Kill closes it, as killing the real process would.
type fakeChrome struct {
	exit    chan struct{}
	killed  atomic.Bool
	cleaned atomic.Bool
}

func newFakeChrome() *fakeChrome { return &fakeChrome{exit: make(chan struct{})} }

func (c *fakeChrome) Cleanup() {
	<-c.exit
	c.cleaned.Store(true)
}

func (c *fakeChrome) Kill() {
	c.killed.Store(true)
	close(c.exit)
}

func TestStopChromeWaitsForExitWithoutKilling(t *testing.T) {
	chrome := newFakeChrome()
	close(chrome.exit) // Chrome already quit after Browser.close

	start := time.Now()
	stopChrome(chrome, time.Minute)

	if chrome.killed.Load() {
		t.Error("killed a Chrome that had exited on its own")
	}
	if !chrome.cleaned.Load() {
		t.Error("profile folder was not removed")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("stopping an exited Chrome took %v", elapsed)
	}
}

func TestStopChromeKillsAChromeThatDoesNotExit(t *testing.T) {
	chrome := newFakeChrome() // never exits on its own

	stopChrome(chrome, 20*time.Millisecond)

	if !chrome.killed.Load() {
		t.Error("a Chrome that kept running was not killed")
	}
	if !chrome.cleaned.Load() {
		t.Error("profile folder was not removed after the kill")
	}
}
