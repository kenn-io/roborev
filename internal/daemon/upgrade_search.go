package daemon

import (
	"context"
	"math"
	"sync"

	"go.kenn.io/roborev/internal/searchdoc"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
)

// upgradeSearcher builds a disposable lexical index from the source snapshot.
type upgradeSearcher struct {
	db    *storage.DB
	mu    sync.Mutex
	index *searchindex.Index
}

func (s *upgradeSearcher) Search(ctx context.Context, params searchindex.SearchParams) (searchindex.SearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index == nil {
		if err := s.build(ctx); err != nil {
			return searchindex.SearchResult{}, err
		}
	}
	result, err := searchindex.NewService(s.db, s.index, nil, nil).Search(ctx, params)
	if err == nil {
		result.Coverage.MirrorComplete = true
		result.Partial = false
	}
	return result, err
}

func (s *upgradeSearcher) build(ctx context.Context) error {
	index, err := searchindex.Open(ctx, ":memory:")
	if err != nil {
		return err
	}
	defer func() {
		if s.index == nil {
			_ = index.Close()
		}
	}()
	after := int64(math.MinInt64)
	for {
		sources, err := s.db.ListSearchDocuments(ctx, after, 500)
		if err != nil {
			return err
		}
		if len(sources) == 0 {
			break
		}
		docs := make([]searchdoc.Document, 0, len(sources))
		for _, source := range sources {
			doc := searchdoc.Render(source)
			if doc.GroupKey == "" {
				doc.GroupKey = doc.DocKey
			}
			docs = append(docs, doc)
			after = source.ReviewID
		}
		if _, err := index.RefreshMirrorPage(ctx, docs, nil); err != nil {
			return err
		}
	}
	s.index = index
	return nil
}

func (s *upgradeSearcher) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index == nil {
		return nil
	}
	err := s.index.Close()
	s.index = nil
	return err
}
