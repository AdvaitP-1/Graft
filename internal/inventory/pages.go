// Package inventory pages through Kubernetes collections using direct API reads.
package inventory

import (
	"context"
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pageSize = 500

type listPointer[T any] interface {
	*T
	client.ObjectList
}

// Walk visits one page at a time. Each read uses a fresh list so a missing
// continuation token on the final page cannot inherit an earlier token.
func Walk[T any, L listPointer[T]](ctx context.Context, reader client.Reader, visit func(L) error, options ...client.ListOption) error {
	opts := new(client.ListOptions).ApplyOptions(options)
	opts.Limit = pageSize
	for {
		page := L(new(T))
		if err := reader.List(ctx, page, opts); err != nil {
			return err
		}
		token := page.GetContinue()
		if token != "" && token == opts.Continue {
			return errors.New("list continuation token did not advance")
		}
		if err := visit(page); err != nil {
			return err
		}
		if token == "" {
			return nil
		}
		opts.Continue = token
	}
}
