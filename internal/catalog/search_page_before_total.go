package catalog

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// totalBehindPageKey marks a count that its page may leave behind.
type totalBehindPageKey struct{}

// readPageBeforeTotal is readSearchRootPage for a client that can take a page
// without its exact total. The page is read first, as for a client that shows no
// total, and nothing of the count is beside it on the disk. If the total is
// there within order.TotalPatience after it, it goes in. If not, the page says
// that more follows and no number.
//
// The count then goes on without the request, one for the whole server, and
// stands back while anybody waits for a page (store.LongRead). The next page and
// the same word again have what it finds (keptSearchTotals).
func (c *Catalog) readPageBeforeTotal(ctx context.Context, query string, keys []core.TitleSearchKey, live []core.Title, filters []core.Filter,
	pluginRanks []core.StoredPluginSearchRank, order core.SearchPageOrder, offset, limit int, leading core.SearchLeadingResults) (core.CanonicalSearchPage, error) {
	patience := order.TotalPatience
	order.TotalPatience = 0
	read := func(ctx context.Context, order core.SearchPageOrder, limit int, leading core.SearchLeadingResults) (core.CanonicalSearchPage, error) {
		return c.readSearchRootPage(ctx, query, keys, live, filters, pluginRanks, order, offset, limit, leading)
	}
	if order.Sort != "" || order.StartAt != 0 || order.AdjacentTo != 0 || limit <= 0 || order.NoTotal {
		return read(ctx, order, limit, leading)
	}
	pageOrder := order
	pageOrder.NoTotal = true
	page, err := read(ctx, pageOrder, limit, nil)
	if err != nil {
		return page, err
	}
	if leading != nil && !page.Named {
		// What may lead a page without a name for the query is asked with the total.
		return read(ctx, order, limit, leading)
	}
	if !page.NoTotal || !c.beginBackground() {
		// It is the last page and tells the total itself, or the server stops.
		return page, ctx.Err()
	}
	type counted struct {
		page core.CanonicalSearchPage
		err  error
	}
	var waits atomic.Bool
	waits.Store(true)
	countCtx, stop := c.publicationLifecycleContext(ctx)
	countCtx = store.WithClientWaiting(context.WithValue(countCtx, totalBehindPageKey{}, true), waits.Load)
	done := make(chan counted, 1)
	go func() {
		defer c.background.Done()
		defer stop()
		if hold := c.holdSearchTotal; hold != nil {
			hold()
		}
		page, err := read(countCtx, order, 0, nil)
		if fail := c.failSearchTotal; fail != nil {
			err = fail()
		}
		done <- counted{page, err}
	}()
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case count := <-done:
		if count.err != nil {
			// The page is a good one, only its number is missing.
			c.log.Debug("catalog: a search page goes out without its total", "err", count.err)
			return page, ctx.Err()
		}
		page.Total, page.ExactTitlePrefix, page.NoTotal = count.page.Total, count.page.ExactTitlePrefix, false
		return page, nil
	case <-ctx.Done():
		stop()
		return page, ctx.Err()
	case <-timer.C:
	}
	waits.Store(false)
	select {
	case c.lateTotal <- struct{}{}:
		go func() {
			<-done
			<-c.lateTotal
		}()
	default:
		// Another one is behind its page still. The next page asks again.
		stop()
	}
	return page, nil
}

// totalGivesWay is a condition for a total's statement under which it stands
// back while somebody waits for a page, once its own page has gone out.
func (c *Catalog) totalGivesWay(ctx context.Context) (condition string, args []any, done func(), err error) {
	if ctx.Value(totalBehindPageKey{}) == nil {
		return "", nil, func() {}, nil
	}
	condition, id, done, err := store.LongRead(ctx, c.db)
	if err != nil {
		return "", nil, nil, err
	}
	return " AND " + condition, []any{id}, done, nil
}
