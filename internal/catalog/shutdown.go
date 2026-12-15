package catalog

// beginBackground admits detached work while the catalogue still owns access
// to its database. The caller must call background.Done after all store use.
func (c *Catalog) beginBackground() bool {
	c.backgroundMu.Lock()
	defer c.backgroundMu.Unlock()
	if c.closed {
		return false
	}
	c.background.Add()
	return true
}

// BackgroundIdle returns a signal for all admitted detached catalogue work,
// including writes that publish a new catalogue generation.
func (c *Catalog) BackgroundIdle() <-chan struct{} { return c.background.Idle() }

// Close waits for detached catalogue work to release the caller-owned store.
// The caller first cancels and joins the catalogue's periodic workers.
func (c *Catalog) Close() {
	c.backgroundMu.Lock()
	c.closed = true
	c.backgroundMu.Unlock()
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
}
