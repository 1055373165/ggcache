package discovery

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestStaticDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewStatic("127.0.0.1:9002", "127.0.0.1:9001", "127.0.0.1:9001")
	peers, err := d.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !slices.Equal(peers, []string{"127.0.0.1:9001", "127.0.0.1:9002"}) {
		t.Fatalf("List = %v", peers)
	}

	ch, err := d.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	d.SetPeers("127.0.0.1:9001", "127.0.0.1:9003")
	select {
	case got := <-ch:
		if !slices.Equal(got, []string{"127.0.0.1:9001", "127.0.0.1:9003"}) {
			t.Fatalf("Watch update = %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for watch update")
	}

	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected watch channel to close on cancel")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for watch channel close")
	}
}
