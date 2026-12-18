package web

import "testing"

func TestTaskWaitIsolation(t *testing.T) {
	var w taskWaiters
	a, b := w.subscribe("alpha", "a"), w.subscribe("beta", "b")
	if w.subscribe("alpha", "a") == nil || w.subscribe("alpha", "a") != nil {
		t.Fatal("grant cap")
	}
	w.wake("alpha")
	w.wake("alpha")
	select {
	case <-a:
	default:
		t.Fatal("missed signal")
	}
	select {
	case <-b:
		t.Fatal("cross-project signal")
	default:
	}
	w.remove(a)
	w.remove(b)
	for i := range 16 {
		if w.subscribe("a", string(rune('a'+i))) == nil {
			t.Fatal("early saturation")
		}
	}
	if w.subscribe("other", "other") != nil {
		t.Fatal("global cap")
	}
	w.wake("a")
	if len(w.active) != 0 {
		t.Fatal("leaked waiters")
	}
}
