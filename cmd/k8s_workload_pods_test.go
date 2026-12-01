package cmd

import (
	"context"
	"errors"
	"regexp"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestK8sOwnedPodNamesUsesOwnershipNotNamePrefix(t *testing.T) {
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "shop", UID: "deployment-api"}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "custom-replica", Namespace: "shop", UID: "replica-api", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: "deployment-api"}}}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "api-other", Namespace: "shop", UID: "replica-other", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: "deployment-other"}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unusual-pod-name", Namespace: "shop", OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", UID: "replica-api"}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-looks-related", Namespace: "shop", OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", UID: "replica-other"}}}},
	)
	names, err := k8sOwnedPodNames(context.Background(), client, k8sDeploymentRequest{Namespace: "shop", Deployment: "api", Kind: "deployment"})
	if err != nil || len(names) != 1 || names[0] != "unusual-pod-name" {
		t.Fatalf("owned deployment pods = %v, error = %v", names, err)
	}
	pattern := k8sWorkloadPodPattern(k8sDeploymentRequest{Deployment: "api", PodNames: names})
	if !regexp.MustCompile("^"+pattern+"$").MatchString("unusual-pod-name") || regexp.MustCompile("^"+pattern+"$").MatchString("api-looks-related") {
		t.Fatalf("resolved selector matched wrong pods: %q", pattern)
	}
}

func TestK8sOwnedStatefulSetPodsAndEmptyLookup(t *testing.T) {
	client := fake.NewSimpleClientset(
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "store", Namespace: "shop", UID: "store-uid"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "renamed-store-pod", Namespace: "shop", OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", UID: "store-uid"}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "store-0", Namespace: "shop", OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", UID: "other-uid"}}}},
	)
	names, err := k8sOwnedPodNames(context.Background(), client, k8sDeploymentRequest{Namespace: "shop", Deployment: "store", Kind: "statefulset"})
	if err != nil || len(names) != 1 || names[0] != "renamed-store-pod" {
		t.Fatalf("owned StatefulSet pods = %v, error = %v", names, err)
	}
	empty, err := k8sOwnedPodNames(context.Background(), fake.NewSimpleClientset(&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "store", Namespace: "shop", UID: "store-uid"}}), k8sDeploymentRequest{Namespace: "shop", Deployment: "store", Kind: "statefulset"})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("successful empty lookup = %v, error = %v", empty, err)
	}
}

func TestK8sPodLookupFailureKeepsNamePatternFallback(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	names, err := k8sOwnedPodNames(context.Background(), client, k8sDeploymentRequest{Namespace: "shop", Deployment: "api", Kind: "deployment"})
	if err == nil || names != nil {
		t.Fatalf("failed lookup = %v, error = %v", names, err)
	}
	pattern := k8sWorkloadPodPattern(k8sDeploymentRequest{Deployment: "api", Kind: "deployment", PodNames: names})
	if !regexp.MustCompile("^" + pattern + "$").MatchString("api-7f8c9d6b5-abc12") {
		t.Fatalf("fallback pattern = %q", pattern)
	}
}

func TestK8sDeploymentRefreshDropsRemovedPodReadings(t *testing.T) {
	model := newK8sDeploymentModel(k8sDeploymentRequest{PodNames: []string{"old"}, From: "10m"})
	model.data.requests = map[string]k8sPodMetric{"old": {latest: 1}, "new": {latest: 2}}
	model.data.errors = map[string]k8sPodMetric{"old": {latest: 1}}
	model.data.duration = map[string]k8sPodMetric{"p95": {latest: 10}}
	updated, _ := model.Update(k8sDeploymentLoadedMsg{loadID: model.loadID, podNames: []string{"new"}, data: k8sDeploymentData{}})
	model = updated.(k8sDeploymentModel)
	if len(model.data.requests) != 1 || model.data.requests["new"].latest != 2 || len(model.data.errors) != 0 || len(model.data.duration) != 0 {
		t.Fatalf("removed pod readings survived refresh: %+v", model.data)
	}
}

func TestK8sDeploymentSuccessfulEmptyLookupClearsOldHTTPReadings(t *testing.T) {
	model := newK8sDeploymentModel(k8sDeploymentRequest{From: "10m"})
	model.data.requests = map[string]k8sPodMetric{"old": {latest: 1}}
	model.data.duration = map[string]k8sPodMetric{"p95": {latest: 10}}
	model.data.cpuLimitComplete = map[string]bool{"old": true}
	updated, _ := model.Update(k8sDeploymentLoadedMsg{loadID: model.loadID, podNames: []string{}, data: k8sDeploymentData{}})
	model = updated.(k8sDeploymentModel)
	if model.request.PodNames == nil || len(model.data.requests) != 0 || len(model.data.duration) != 0 || len(model.data.cpuLimitComplete) != 0 {
		t.Fatalf("successful empty pod lookup kept old readings: %+v", model.data)
	}
}
