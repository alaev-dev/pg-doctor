package server

import (
	"fmt"
	"testing"
)

func TestLimiterMemoryIsBoundedByForgettingEveryKeyAtTheCap(t *testing.T) {
	k := newKeyedLimiter(60, 1)
	first := k.get("key-0")
	for i := 1; i < maxLimiterKeys; i++ {
		k.get(fmt.Sprintf("key-%d", i))
	}
	if k.get("key-0") != first {
		t.Fatal("a known key must keep its limiter below the cap")
	}
	k.get("one-key-too-many")
	if len(k.byKey) != 1 {
		t.Fatalf("want only the new key after reaching the cap, got %d keys", len(k.byKey))
	}
	if k.get("key-0") == first {
		t.Error("a key seen before the cap must get a fresh limiter")
	}
}
