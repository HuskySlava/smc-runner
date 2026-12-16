package main

import "testing"

func TestGreet(t *testing.T) {
	if got := greet("Ann"); got != "Hello, Ann!" {
		t.Fatalf("got %q", got)
	}
}
