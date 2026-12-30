// Package kubelist lists Kubernetes objects in pages. It imports nothing internal.
package kubelist

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Page bounds each list call, so a large cluster is read in pages, not one huge response.
const Page = 500

// continuer is any list response: typed lists and UnstructuredList carry a continue token.
type continuer interface{ GetContinue() string }

// All lists every item through list, Page at a time, following continue tokens. A token
// that expired mid-way (410 Gone: the list changed too much) restarts the list once from the
// start, as client-go's pager does.
func All[T any, L continuer](ctx context.Context, opts metav1.ListOptions,
	list func(context.Context, metav1.ListOptions) (L, error), items func(L) []T) ([]T, error) {
	opts.Limit = Page
	var out []T
	restarted := false
	for {
		page, err := list(ctx, opts)
		if apierrors.IsResourceExpired(err) && opts.Continue != "" && !restarted {
			restarted, out, opts.Continue = true, nil, ""
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, items(page)...)
		next := page.GetContinue()
		if next == "" {
			return out, nil
		}
		opts.Continue = next
	}
}
