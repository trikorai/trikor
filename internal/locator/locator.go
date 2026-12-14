// Package locator maps a cluster workload to the Git file that owns its resources (docs/architecture.md §9).
package locator

import (
	"context"

	"github.com/gitsize/gitsize/internal/domain"
)

// Locator finds the source of a workload. nil, nil means "not mine, try the next one".
// A non-nil error means this locator owns the workload but cannot handle it (reported, not retried).
type Locator interface {
	Name() string
	Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error)
}

// Chain tries locators in order; the first non-nil location or error wins.
type Chain []Locator

// Name implements Locator.
func (Chain) Name() string { return "chain" }

// Locate implements Locator.
func (c Chain) Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error) {
	for _, l := range c {
		loc, err := l.Locate(ctx, w)
		if err != nil || loc != nil {
			return loc, err
		}
	}
	return nil, nil
}
