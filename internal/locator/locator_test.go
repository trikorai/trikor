package locator

import (
	"context"
	"errors"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

type fake struct {
	loc    *domain.SourceLocation
	err    error
	called *int
}

func (fake) Name() string { return "fake" }
func (f fake) Locate(context.Context, domain.Workload) (*domain.SourceLocation, error) {
	*f.called++
	return f.loc, f.err
}

func TestChain(t *testing.T) {
	found := &domain.SourceLocation{FilePath: "a.yaml"}
	boom := errors.New("owned but unsupported")
	tests := []struct {
		name      string
		links     []fake
		wantLoc   *domain.SourceLocation
		wantErr   error
		wantCalls int
	}{
		{"empty chain", nil, nil, nil, 0},
		{"nobody owns it", []fake{{}, {}}, nil, nil, 2},
		{"first match wins", []fake{{}, {loc: found}, {loc: &domain.SourceLocation{}}}, found, nil, 2},
		{"error stops the chain", []fake{{err: boom}, {loc: found}}, nil, boom, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			var c Chain
			for _, l := range tt.links {
				l.called = &calls
				c = append(c, l)
			}
			loc, err := c.Locate(context.Background(), domain.Workload{})
			if loc != tt.wantLoc || !errors.Is(err, tt.wantErr) || calls != tt.wantCalls {
				t.Errorf("loc=%v err=%v calls=%d, want %v %v %d", loc, err, calls, tt.wantLoc, tt.wantErr, tt.wantCalls)
			}
			if c.Name() != "chain" {
				t.Errorf("Name = %q", c.Name())
			}
		})
	}
}
