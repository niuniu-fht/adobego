package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPoolHasNoConcurrencyLimitAndHonorsCooldown(t *testing.T) {
	p, err := OpenTokenPool(filepath.Join(t.TempDir(), "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Add("token-a", "token-b"); err != nil {
		t.Fatal(err)
	}
	l1, err := p.Acquire(context.Background(), nil, "round_robin")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := p.Acquire(context.Background(), nil, "round_robin")
	if err != nil {
		t.Fatal(err)
	}
	l3, err := p.Acquire(context.Background(), nil, "round_robin")
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Release()
	defer l2.Release()
	defer l3.Release()
	if l3.Token.ID != l1.Token.ID {
		t.Fatal("round robin should reuse a busy token without an internal concurrency limit")
	}
	p.Cooldown(l1.Token.ID, time.Minute, "429")
	l4, err := p.Acquire(context.Background(), nil, "round_robin")
	if err != nil {
		t.Fatal(err)
	}
	defer l4.Release()
	if l4.Token.ID == l1.Token.ID {
		t.Fatal("cooling token selected")
	}
}
