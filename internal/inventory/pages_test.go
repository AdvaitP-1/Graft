package inventory

import (
	"context"
	"errors"
	"testing"

	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type pages struct {
	client.Reader
	list func(*core.PodList, *client.ListOptions) error
}

func (p pages) List(_ context.Context, list client.ObjectList, options ...client.ListOption) error {
	return p.list(list.(*core.PodList), new(client.ListOptions).ApplyOptions(options))
}

func TestWalkPreservesScopeAndStopsOnRepeatedToken(t *testing.T) {
	count := 0
	reader := pages{list: func(page *core.PodList, opts *client.ListOptions) error {
		count++
		if count > 2 {
			t.Fatal("repeated a stale cursor")
		}
		if opts.Namespace != "runtime" || opts.LabelSelector.String() != "team=alpha" || opts.Limit != pageSize {
			t.Fatalf("lost list scope: %+v", opts)
		}
		if page.Continue != "" || (count == 2 && opts.Continue != "token") {
			t.Fatal("unexpected cursor")
		}
		page.Continue = "token"
		return nil
	}}
	err := Walk(t.Context(), reader, func(*core.PodList) error { return nil }, client.InNamespace("runtime"), client.MatchingLabels{"team": "alpha"})
	if err == nil || count != 2 {
		t.Fatalf("expected cursor error after two reads, got %d and %v", count, err)
	}
}

func TestWalkPropagatesVisitorFailure(t *testing.T) {
	stopped := errors.New("stop")
	reader := pages{list: func(page *core.PodList, _ *client.ListOptions) error {
		page.Continue = "another"
		return nil
	}}
	if err := Walk(t.Context(), reader, func(*core.PodList) error { return stopped }); !errors.Is(err, stopped) {
		t.Fatal(err)
	}
}
