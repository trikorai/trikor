package kubelist

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type page struct {
	items []int
	next  string
}

func (p *page) GetContinue() string { return p.next }

// server returns n items, 2 per page; expire lists the offsets whose token answers 410 once each.
func server(n int, expire ...int) (func(context.Context, metav1.ListOptions) (*page, error), *int) {
	calls := 0
	expired := map[int]bool{}
	return func(_ context.Context, o metav1.ListOptions) (*page, error) {
		calls++
		if o.Limit != Page {
			return nil, errors.New("no limit")
		}
		from, _ := strconv.Atoi(o.Continue)
		if o.Continue != "" && slices.Contains(expire, from) && !expired[from] {
			expired[from] = true
			return nil, apierrors.NewResourceExpired("expired")
		}
		p := &page{}
		for i := from; i < min(from+2, n); i++ {
			p.items = append(p.items, i)
		}
		if from+2 < n {
			p.next = strconv.Itoa(from + 2)
		}
		return p, nil
	}, &calls
}

func items(p *page) []int { return p.items }

func TestAll(t *testing.T) {
	for _, tt := range []struct {
		name      string
		n         int
		expire    []int
		wantCalls int
		wantErr   bool
	}{
		{name: "one page", n: 2, wantCalls: 1},
		{name: "three pages", n: 5, wantCalls: 3},
		{name: "expired token: restart once, no duplicates", n: 5, expire: []int{2}, wantCalls: 5},
		{name: "expired again after the restart: an error", n: 5, expire: []int{2, 4}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			list, calls := server(tt.n, tt.expire...)
			got, err := All(context.Background(), metav1.ListOptions{}, list, items)
			if tt.wantErr {
				if !apierrors.IsResourceExpired(err) {
					t.Fatalf("err = %v, want the expiry", err)
				}
				return
			}
			want := make([]int, tt.n)
			for i := range want {
				want[i] = i
			}
			if err != nil || !slices.Equal(got, want) || *calls != tt.wantCalls {
				t.Fatalf("got %v (%d calls), %v; want %v in %d calls", got, *calls, err, want, tt.wantCalls)
			}
		})
	}
	boom := errors.New("boom")
	if _, err := All(context.Background(), metav1.ListOptions{}, func(context.Context, metav1.ListOptions) (*page, error) { return nil, boom }, items); !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
}
