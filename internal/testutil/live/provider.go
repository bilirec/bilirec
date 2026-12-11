package live

import (
	"context"
	"sync"
)

// provider yields candidate live room IDs. It knows nothing about testing.TB,
// caching, or how callers pick rooms.
type provider interface {
	roomIDs(ctx context.Context) ([]int, error)
}

// cachingProvider memoizes the first result of next so a test binary queries the
// upstream API once. Callers may mutate the returned slice; it is a copy.
type cachingProvider struct {
	next provider
	once sync.Once
	ids  []int
	err  error
}

func newCachingProvider(next provider) *cachingProvider {
	return &cachingProvider{next: next}
}

func (p *cachingProvider) roomIDs(ctx context.Context) ([]int, error) {
	p.once.Do(func() {
		p.ids, p.err = p.next.roomIDs(ctx)
	})
	if p.err != nil {
		return nil, p.err
	}
	return append([]int(nil), p.ids...), nil
}

var defaultProvider provider = newCachingProvider(areaProvider{})
