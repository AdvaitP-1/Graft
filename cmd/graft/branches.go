package main

import (
	"context"
	"errors"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/gentype"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	requestKey   = "graft.dev/request-id"
	listPageSize = 100
)

var (
	errConflict = errors.New("branch conflict")
	errFailed   = errors.New("branch failed")
)

type branches = gentype.ClientWithList[*graft.DatabaseBranch, *graft.DatabaseBranchList]

func (o options) client() (*branches, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.kubeconfig
	overrides := &clientcmd.ConfigOverrides{CurrentContext: o.kubeContext}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, err
	}
	s := runtime.NewScheme()
	if err := graft.AddToScheme(s); err != nil {
		return nil, err
	}
	cfg.GroupVersion = &graft.GroupVersion
	cfg.APIPath = "/apis"
	cfg.NegotiatedSerializer = serializer.NewCodecFactory(s).WithoutConversion()
	cfg.WarningHandlerWithContext = rest.NoWarnings{}
	cfg.UserAgent = "graft"
	c, err := rest.RESTClientFor(cfg)
	if err != nil {
		return nil, err
	}
	return gentype.NewClientWithList("databasebranches", c, runtime.NewParameterCodec(s), o.namespace,
		func() *graft.DatabaseBranch { return &graft.DatabaseBranch{} },
		func() *graft.DatabaseBranchList { return &graft.DatabaseBranchList{} }), nil
}

func (o options) execute(ctx context.Context, c *branches) ([]result, error) {
	var branch *graft.DatabaseBranch
	var err error
	switch o.command {
	case "list":
		return listBranches(ctx, c)
	case "create":
		branch, err = o.create(ctx, c)
	case "wait":
		branch, err = o.wait(ctx, c)
	case "delete":
		branch, err = o.delete(ctx, c)
		if apierrors.IsNotFound(err) {
			return []result{{Namespace: o.namespace, Name: o.name, UID: o.uid, Phase: "Deleted"}}, nil
		}
	case "status":
		branch, err = o.get(ctx, c)
	}
	if err != nil {
		return nil, err
	}
	return []result{describe(branch)}, nil
}

func listBranches(ctx context.Context, c *branches) ([]result, error) {
	rows := make([]result, 0)
	opts := metav1.ListOptions{Limit: listPageSize}
	for {
		list, err := c.List(ctx, opts)
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			rows = append(rows, describe(&list.Items[i]))
		}
		if list.Continue == "" {
			return rows, nil
		}
		if list.Continue == opts.Continue {
			return nil, errors.New("branch list did not advance")
		}
		opts.Continue = list.Continue
	}
}

func (o options) get(ctx context.Context, c *branches) (*graft.DatabaseBranch, error) {
	b, err := c.Get(ctx, o.name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if (o.uid != "" && o.uid != string(b.UID)) || (o.requestID != "" && o.requestID != b.Annotations[requestKey]) {
		return nil, errConflict
	}
	return b, nil
}

func (o options) create(ctx context.Context, c *branches) (*graft.DatabaseBranch, error) {
	desired := &graft.DatabaseBranch{
		ObjectMeta: metav1.ObjectMeta{Name: o.name, Namespace: o.namespace},
		Spec:       graft.DatabaseBranchSpec{TemplateRef: o.template, TTL: metav1.Duration{Duration: o.ttl}},
	}
	if o.requestID != "" {
		desired.Annotations = map[string]string{requestKey: o.requestID}
	}

	// A full count quota can deny a duplicate POST before the name collision is detected.
	b, err := o.get(ctx, c)
	if apierrors.IsNotFound(err) {
		b, err = c.Create(ctx, desired, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) || apierrors.IsForbidden(err) {
			existing, getErr := o.get(ctx, c)
			if !apierrors.IsNotFound(getErr) {
				b, err = existing, getErr
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if b.Spec != desired.Spec || b.Annotations[requestKey] != o.requestID || !b.DeletionTimestamp.IsZero() {
		return nil, errConflict
	}
	return b, nil
}

func phase(b *graft.DatabaseBranch) string {
	if !b.DeletionTimestamp.IsZero() {
		return "Deleting"
	}
	if b.Status.ObservedGeneration != b.Generation || b.Status.Phase == "" {
		return "Pending"
	}
	if b.Status.Phase == "Ready" {
		condition := meta.FindStatusCondition(b.Status.Conditions, "Ready")
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != b.Generation ||
			b.Status.SecretName == "" || b.Status.Endpoint == "" {
			return "Pending"
		}
	}
	return b.Status.Phase
}

func (o options) wait(ctx context.Context, c *branches) (*graft.DatabaseBranch, error) {
	var branch *graft.DatabaseBranch
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		b, err := o.get(ctx, c)
		if err != nil {
			return false, err
		}
		o.uid = string(b.UID)
		switch phase(b) {
		case "Deleting":
			return false, errConflict
		case "Failed":
			return false, errFailed
		case "Ready":
			branch = b
			return true, nil
		default:
			return false, nil
		}
	})
	return branch, err
}

func (o options) delete(ctx context.Context, c *branches) (*graft.DatabaseBranch, error) {
	b, err := o.get(ctx, c)
	if err != nil || !b.DeletionTimestamp.IsZero() {
		return b, err
	}
	err = c.Delete(ctx, b.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion},
	})
	now := metav1.Now()
	b.DeletionTimestamp = &now
	return b, err
}
