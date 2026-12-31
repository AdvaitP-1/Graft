package controller

import (
	"context"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

const (
	templateIndex = "spec.templateRef"
	uidIndex      = "metadata.uid"
)

func WatchOptions(preview, runtime string) (cache.Options, error) {
	owned, err := labels.Parse(ownerLabel)
	if err != nil {
		return cache.Options{}, err
	}
	return cache.Options{
		ReaderFailOnMissingInformer: true,
		DefaultNamespaces:           map[string]cache.Config{preview: {}},
		ByObject: map[client.Object]cache.ByObject{
			&rbacv1.RoleBinding{}:           {Namespaces: map[string]cache.Config{preview: {}}, Field: fields.OneTermEqualSelector("metadata.name", cleanupBinding)},
			&graft.DatabaseTemplate{}:       {Namespaces: map[string]cache.Config{runtime: {}}},
			&corev1.Pod{}:                   {Namespaces: map[string]cache.Config{runtime: {}}, Label: owned},
			&corev1.PersistentVolumeClaim{}: {Namespaces: map[string]cache.Config{runtime: {}}, Label: owned},
		},
	}, nil
}

func (r *Reconciler) Setup(ctx context.Context, mgr ctrl.Manager, preview string) error {
	index := mgr.GetFieldIndexer()
	if err := index.IndexField(ctx, &graft.DatabaseBranch{}, templateIndex, byTemplate); err != nil {
		return err
	}
	if err := index.IndexField(ctx, &graft.DatabaseBranch{}, uidIndex, byUID); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&rbacv1.RoleBinding{}).
		Complete(&bindingReconciler{Client: r.Client, preview: preview}); err != nil {
		return err
	}
	enqueue := handler.EnqueueRequestsFromMapFunc(branchRequests(mgr.GetCache(), preview, r.RuntimeNamespace))
	return ctrl.NewControllerManagedBy(mgr).
		For(&graft.DatabaseBranch{}).
		Watches(&graft.DatabaseTemplate{}, enqueue).
		Watches(&corev1.Pod{}, enqueue).
		Watches(&corev1.PersistentVolumeClaim{}, enqueue).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4, ReconciliationTimeout: 15 * time.Second}).
		Complete(r)
}

func byTemplate(obj client.Object) []string {
	return []string{obj.(*graft.DatabaseBranch).Spec.TemplateRef}
}

func byUID(obj client.Object) []string {
	return []string{string(obj.GetUID())}
}

func branchRequests(reader client.Reader, preview, runtime string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []ctrl.Request {
		if obj.GetNamespace() != runtime {
			return nil
		}
		var index, value string
		switch obj.(type) {
		case *graft.DatabaseTemplate:
			index, value = templateIndex, obj.GetName()
		case *corev1.Pod, *corev1.PersistentVolumeClaim:
			index, value = uidIndex, obj.GetLabels()[ownerLabel]
		}
		if value == "" {
			return nil
		}
		var branches graft.DatabaseBranchList
		if err := reader.List(ctx, &branches, client.InNamespace(preview), client.MatchingFields{index: value}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Looking up branches", "index", index)
			return nil
		}
		requests := make([]ctrl.Request, len(branches.Items))
		for i := range branches.Items {
			requests[i].NamespacedName = client.ObjectKeyFromObject(&branches.Items[i])
		}
		return requests
	}
}
