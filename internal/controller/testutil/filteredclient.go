package testutil

import (
	"context"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LabelFilteredClient mimics a client backed by a label-filtered cache: Get reports NotFound for objects
// whose labels don't match Selector, while writes go straight to the wrapped client.
type LabelFilteredClient struct {
	client.Client

	Selector labels.Selector
}

// Get returns NotFound for objects that don't match the selector.
func (c LabelFilteredClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err //nolint:wrapcheck // mimics client behavior
	}

	if !c.Selector.Matches(labels.Set(obj.GetLabels())) {
		return k8serrors.NewNotFound(schema.GroupResource{}, key.Name)
	}

	return nil
}
