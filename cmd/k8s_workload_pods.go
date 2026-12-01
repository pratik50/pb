package cmd

import (
	"context"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// resolveK8sWorkloadPods reads live ownership from the selected kubeconfig context.
func resolveK8sWorkloadPods(request k8sDeploymentRequest) ([]string, error) {
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: request.Context},
	).ClientConfig()
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(k8sRequestContext(request.ctx), 5*time.Second)
	defer cancel()
	return k8sOwnedPodNames(ctx, client, request)
}

func k8sOwnedPodNames(ctx context.Context, client kubernetes.Interface, request k8sDeploymentRequest) ([]string, error) {
	pods, err := client.CoreV1().Pods(request.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var ownerUIDs map[types.UID]bool
	if request.Kind == "statefulset" {
		workload, err := client.AppsV1().StatefulSets(request.Namespace).Get(ctx, request.Deployment, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		ownerUIDs = map[types.UID]bool{workload.UID: true}
	} else {
		workload, err := client.AppsV1().Deployments(request.Namespace).Get(ctx, request.Deployment, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		replicas, err := client.AppsV1().ReplicaSets(request.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		ownerUIDs = make(map[types.UID]bool)
		for _, replica := range replicas.Items {
			for _, owner := range replica.OwnerReferences {
				if owner.Kind == "Deployment" && owner.UID == workload.UID {
					ownerUIDs[replica.UID] = true
				}
			}
		}
	}
	names := make([]string, 0)
	for _, pod := range pods.Items {
		for _, owner := range pod.OwnerReferences {
			if ownerUIDs[owner.UID] && (request.Kind == "statefulset" && owner.Kind == "StatefulSet" || request.Kind != "statefulset" && owner.Kind == "ReplicaSet") {
				names = append(names, pod.Name)
				break
			}
		}
	}
	sort.Strings(names)
	return names, nil
}
