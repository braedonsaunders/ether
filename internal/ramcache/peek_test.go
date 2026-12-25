package ramcache

import "testing"

func TestPeekLeavesTheOrder(t *testing.T) {
	c := New()
	defer c.Close()
	c.budget = func() (int64, int64) { return 1 << 30, 1 << 30 }
	c.SetBudget(1 << 20)
	first, second := Key{ID: "a", Index: 1}, Key{ID: "a", Index: 2}
	c.Put(first, "one", 10)
	c.Put(second, "two", 10)
	if got := c.Peek(first); got != "one" {
		t.Fatalf("peeked %v", got)
	}
	if key, _, _ := c.items.Oldest(); key != first {
		t.Error("a look made the block a used one")
	}
	if got := (*Cache)(nil).Peek(first); got != nil || c.Peek(Key{ID: "b"}) != nil {
		t.Error("found something that is not there")
	}
}
