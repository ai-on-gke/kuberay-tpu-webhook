package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	jsonpatch "github.com/evanphx/json-patch/v5"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	"github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	kueuev1beta2 "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/controller/constants"
)

// getTestCPUWorker returns a template for a Ray Pod that requests CPUs.
func getTestCPUWorker(clusterName string, groupName string, namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cpu-pod",
			Namespace: namespace,
			Labels: map[string]string{
				utils.RayNodeLabelKey:      "yes",
				utils.RayClusterLabelKey:   clusterName,
				utils.RayNodeGroupLabelKey: groupName,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "ray-worker",
				},
			},
			NodeSelector: map[string]string{},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "ray-worker",
					State: corev1.ContainerState{},
				},
			},
		},
	}
}

// getTestTPUWorker returns template for a TPU Ray worker pod
func getTestTPUWorker(clusterName string, groupName string, namespace string, accelerator string, topology string, tpuResource string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tpu-pod",
			Namespace: namespace,
			Labels: map[string]string{
				utils.RayNodeLabelKey:      "yes",
				utils.RayClusterLabelKey:   clusterName,
				utils.RayNodeGroupLabelKey: groupName,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "ray-worker",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"google.com/tpu": resource.MustParse(tpuResource),
						},
						Requests: corev1.ResourceList{
							"google.com/tpu": resource.MustParse(tpuResource),
						},
					},
					Env: []corev1.EnvVar{},
				},
			},
			NodeSelector: map[string]string{
				gkeTPUAcceleratorLabel: accelerator,
				tpuTopologyLabel:       topology,
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "ray-worker",
					State: corev1.ContainerState{},
				},
			},
		},
	}
}

// getTestPods returns a list of Ray Pods based on the provided worker template.
func getTestPods(templatePod *corev1.Pod, clusterName string, namespace string, numPods int) []*corev1.Pod {
	testPods := []*corev1.Pod{
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "headNode",
				Namespace: namespace,
				Labels: map[string]string{
					utils.RayNodeLabelKey:      "yes",
					utils.RayClusterLabelKey:   clusterName,
					utils.RayNodeTypeLabelKey:  string(rayv1.HeadNode),
					utils.RayNodeGroupLabelKey: "head-group",
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:    "ray-head",
						Image:   "rayproject/autoscaler",
						Command: []string{"python"},
						Args:    []string{"/opt/code.py"},
					},
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: "1.2.3.4",
				ContainerStatuses: []corev1.ContainerStatus{
					{
						Name:  "ray-head",
						State: corev1.ContainerState{},
					},
				},
			},
		},
	}
	// add numPods worker pods with unique names
	for i := 0; i < numPods; i++ {
		templatePodCopy := templatePod.DeepCopy()
		templatePodCopy.Name = fmt.Sprintf("%s-%d", templatePod.Name, i)
		templatePodCopy.Labels[utils.RayNodeTypeLabelKey] = string(rayv1.WorkerNode)
		testPods = append(testPods, templatePodCopy)
	}
	return testPods
}

// getTestInterceptedTPUPods returns numOfHosts * numSlices TPU worker pods with env vars set
func getTestInterceptedTPUPods(templatePod *corev1.Pod, numPods int, numSlices int, numOfHosts int) []*corev1.Pod {
	testInterceptedTPUPods := []*corev1.Pod{}
	hostnames := ""
	for i := 0; i < numPods; i++ {
		replicaID := i / numOfHosts
		workerID := i % numOfHosts

		// generate new batch of hostnames for slice
		if workerID == 0 {
			tempHostNames := make([]string, numOfHosts)
			groupName := templatePod.Labels[utils.RayNodeGroupLabelKey]
			for ind := 0; ind < numOfHosts; ind++ {
				tempHostNames[ind] = fmt.Sprintf("%s-%d-%d", groupName, replicaID, workerID)
			}
			hostnames = strings.Join(tempHostNames, ",")
		}

		// set fields for new Pod
		testTPUWorkerCopy := templatePod.DeepCopy()
		groupName := templatePod.Labels[utils.RayNodeGroupLabelKey]
		replicaIndex := fmt.Sprintf("%s-%d", groupName, replicaID)
		env := []corev1.EnvVar{
			{
				Name:  "TPU_WORKER_ID",
				Value: fmt.Sprint(workerID),
			},
			{
				Name:  "TPU_WORKER_HOSTNAMES",
				Value: hostnames,
			},
			{
				Name:  "TPU_NAME",
				Value: replicaIndex,
			},
			{
				Name: "TPU_DEVICE_PLUGIN_HOST_IP",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "status.hostIP",
					},
				},
			},
			{
				Name:  "TPU_DEVICE_PLUGIN_ADDR",
				Value: "$(TPU_DEVICE_PLUGIN_HOST_IP):2112",
			},
		}
		testTPUWorkerCopy.Spec.Containers[0].Env = env
		testTPUWorkerCopy.Name = fmt.Sprintf("%s-%d", "intercepted-tpu-pod", i)
		testTPUWorkerCopy.Labels[legacyReplicaIndexLabelKey] = replicaIndex
		testInterceptedTPUPods = append(testInterceptedTPUPods, testTPUWorkerCopy)
	}
	return testInterceptedTPUPods
}

func getTestTPUWorkerGroup(groupName string, numOfHosts int32, numReplicas int32, accelerator string, topology string, tpuResource string) *rayv1.WorkerGroupSpec {
	return &rayv1.WorkerGroupSpec{
		Replicas:    pointer.Int32(numReplicas),
		MinReplicas: pointer.Int32(0),
		MaxReplicas: pointer.Int32(10000),
		NumOfHosts:  numOfHosts,
		GroupName:   groupName,
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "ray-worker",
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"google.com/tpu": resource.MustParse(tpuResource),
							},
							Requests: corev1.ResourceList{
								"google.com/tpu": resource.MustParse(tpuResource),
							},
						},
						Env: []corev1.EnvVar{
							{
								Name: "MY_POD_IP",
								ValueFrom: &corev1.EnvVarSource{
									FieldRef: &corev1.ObjectFieldSelector{
										FieldPath: "status.podIP",
									},
								},
							},
						},
					},
				},
				NodeSelector: map[string]string{
					gkeTPUAcceleratorLabel: accelerator,
					tpuTopologyLabel:       topology,
				},
			},
		},
	}
}

func getTestAdmissionReview(kind string, operation string) *admissionv1.AdmissionReview {
	return &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID: "1",
			Kind: metav1.GroupVersionKind{
				Kind: kind,
			},
			Operation: admissionv1.Operation(operation),
			// set these values inside test
			Object: runtime.RawExtension{
				Raw:    nil,
				Object: nil,
			},
			OldObject: runtime.RawExtension{
				Raw:    nil,
				Object: nil,
			},
		},
	}
}

// getTestRayCluster returns a RayCluster manifest with a TPU worker group
func getTestRayCluster(clusterName string, groupName string, namespace string, numOfHosts int32, numReplicas int32, tpuResource string, accelerator string, topology string, enableGPU bool) *rayv1.RayCluster {
	rayCluster := &rayv1.RayCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName,
			Namespace: namespace,
		},
		Spec: rayv1.RayClusterSpec{
			HeadGroupSpec: rayv1.HeadGroupSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "ray-head",
							},
						},
					},
				},
			},
			WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
				{
					Replicas:    pointer.Int32(numReplicas),
					MinReplicas: pointer.Int32(0),
					MaxReplicas: pointer.Int32(10000),
					NumOfHosts:  numOfHosts,
					GroupName:   groupName,
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name: "ray-worker",
									Resources: corev1.ResourceRequirements{
										Requests: corev1.ResourceList{
											"cpu":            resource.MustParse("1"),
											"google.com/tpu": resource.MustParse(tpuResource),
										},
										Limits: corev1.ResourceList{
											"cpu":            resource.MustParse("1"),
											"google.com/tpu": resource.MustParse(tpuResource),
										},
									},
									Env: []corev1.EnvVar{
										{
											Name: "MY_POD_IP",
											ValueFrom: &corev1.EnvVarSource{
												FieldRef: &corev1.ObjectFieldSelector{
													FieldPath: "status.podIP",
												},
											},
										},
									},
								},
							},
							NodeSelector: map[string]string{
								gkeTPUAcceleratorLabel: accelerator,
								tpuTopologyLabel:       topology,
							},
						},
					},
				},
			},
		},
	}

	if enableGPU {
		gpuGroup := rayv1.WorkerGroupSpec{
			Replicas:    pointer.Int32(numReplicas),
			MinReplicas: pointer.Int32(0),
			MaxReplicas: pointer.Int32(10000),
			NumOfHosts:  1,
			GroupName:   "gpu-group",
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "ray-worker",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"cpu":            resource.MustParse("1"),
									"nvidia.com/gpu": resource.MustParse("4"),
								},
								Limits: corev1.ResourceList{
									"cpu":            resource.MustParse("1"),
									"nvidia.com/gpu": resource.MustParse("4"),
								},
							},
							Env: []corev1.EnvVar{
								{
									Name: "MY_POD_IP",
									ValueFrom: &corev1.EnvVarSource{
										FieldRef: &corev1.ObjectFieldSelector{
											FieldPath: "status.podIP",
										},
									},
								},
							},
						},
					},
					NodeSelector: map[string]string{},
				},
			},
		}
		rayCluster.Spec.WorkerGroupSpecs = append(rayCluster.Spec.WorkerGroupSpecs, gpuGroup)
	}

	return rayCluster
}

// setupInformer creates a PodLister from the provided pods using a static indexer.
func setupInformer(pods ...*corev1.Pod) listersv1.PodLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, pod := range pods {
		indexer.Add(pod)
	}
	return listersv1.NewPodLister(indexer)
}

// setupNodeInformer creates a NodeLister from the provided nodes using a static indexer.
func setupNodeInformer(nodes ...*corev1.Node) listersv1.NodeLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, node := range nodes {
		indexer.Add(node)
	}
	return listersv1.NewNodeLister(indexer)
}

func Test_GetReplicaIndex(t *testing.T) {
	tests := map[string]struct {
		sliceToTPUHosts      map[slice][]int
		expectedReplicaIndex int
	}{
		"nil sliceToTPUHosts": {
			// defaults to assigning Pod to replica 0
			sliceToTPUHosts:      nil,
			expectedReplicaIndex: 0,
		},
		"empty sliceToTPUHosts": {
			// should assign Pod to replica 0 since no other Pods in slice
			sliceToTPUHosts:      make(map[slice][]int),
			expectedReplicaIndex: 0,
		},
		"single-host worker group missing worker": {
			// should assign Pod to replica 0 since # workers < 1 for that slice
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(1)}: []int{},
			},
			expectedReplicaIndex: 0,
		},
		"single-host worker group with all workers created": {
			// should assign Pod to replica 1 since one existing slice with all workers created
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(1)}: []int{0},
			},
			expectedReplicaIndex: 1,
		},
		"multi-host worker group missing worker": {
			// should assign Pod to replica 0 since # workers < 4 for that slice
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2},
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)}: []int{0, 1, 2, 3},
			},
			expectedReplicaIndex: 0,
		},
		"multi-host worker group with all workers created": {
			// should assign Pod to replica 1 since one existing slice with all workers created
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
			},
			expectedReplicaIndex: 1,
		},
		"multi-slice worker group": {
			// should assign Pod to replica 3 since 3 existing slices with all workers created
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 2, int32(4)}: []int{0, 1, 2, 3},
			},
			expectedReplicaIndex: 3,
		},
		"multi-slice gap filling - lower index missing": {
			// should assign Pod to replica 0 even if replica 1 exists, if 0 is missing
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)}: []int{0, 1, 2, 3},
			},
			expectedReplicaIndex: 0,
		},
		"multi-slice gap filling - middle index missing": {
			// should assign Pod to replica 1 if 0 and 2 exist but 1 is missing
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 2, int32(4)}: []int{0, 1, 2, 3},
			},
			expectedReplicaIndex: 1,
		},
		"multi-slice gap filling - ignore other group": {
			// should assign Pod to replica 1 if 0 and 2 exist but 1 is missing
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "other-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 2, int32(4)}:  []int{0, 1, 2, 3},
			},
			expectedReplicaIndex: 0,
		},
		"multi-slice gap filling - prefer completing slice": {
			// should assign Pod to replica 1 to complete the slice despite 0 missing
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(2)}: []int{0},
			},
			expectedReplicaIndex: 1,
		},
		"multi-slice gap filling - no panic on empty with >1 sliceToTPUHosts": {
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "other-group", "test-namespace", 1, int32(2)}: []int{0},
			},
			expectedReplicaIndex: 0,
		},
	}

	// validate getReplicaIndex() returns the expected Replica ID for TPU pods in varying pod slices
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			replicaIndex := getReplicaIndex(tc.sliceToTPUHosts, "test-cluster", "test-group", "test-namespace")
			assert.Equal(t, tc.expectedReplicaIndex, replicaIndex)
		})
	}
}

func Test_GetNextWorkerID(t *testing.T) {
	tests := map[string]struct {
		sliceToTPUHosts     map[slice][]int
		podSlice            slice
		replicaIndex        int
		expectedError       error
		expectedTPUWorkerID int
	}{
		"nil sliceToTPUHosts": {
			// defaults to assigning Pod to TPU_WORKER_ID=0
			sliceToTPUHosts:     nil,
			podSlice:            slice{"test-cluster", "test-group", "test-namespace", 0, int32(1)},
			replicaIndex:        0,
			expectedTPUWorkerID: 0,
		},
		"empty sliceToTPUHosts": {
			// should assign Pod to TPU_WORKER_ID=0 since no other Pods in slice
			sliceToTPUHosts:     make(map[slice][]int),
			podSlice:            slice{"test-cluster", "test-group", "test-namespace", 0, int32(1)},
			replicaIndex:        0,
			expectedTPUWorkerID: 0,
		},
		"single-host worker group with empty worker ID list": {
			// should assign Pod to TPU_WORKER_ID=0 since # workers < 1 for that slice
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(1)}: []int{},
			},
			podSlice:            slice{"test-cluster", "test-group", "test-namespace", 0, int32(1)},
			replicaIndex:        0,
			expectedTPUWorkerID: 0,
		},
		"multi-host worker group with deleted worker": {
			// should assign Pod to TPU_WORKER_ID=2 since that's the next lowest int ID in the slice
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{3, 0, 1},
			},
			podSlice:            slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)},
			replicaIndex:        0,
			expectedTPUWorkerID: 2,
		},
		"multi-host worker group with # worker IDs < NumOfHosts": {
			// should assign Pod to TPU_WORKER_ID=3 since that's the next lowest int ID in the slice
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)}: []int{0, 1, 2},
			},
			podSlice:            slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)},
			replicaIndex:        1,
			expectedTPUWorkerID: 3,
		},
		"multi-host worker group with incorrectly assigned worker IDs": {
			// should error since two or more Pods in a slice have identical TPU_WORKER_IDs
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)}: []int{0, 1, 1},
			},
			podSlice:      slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)},
			replicaIndex:  1,
			expectedError: errors.New("Identical TPU_WORKER_ID assigned to multiple TPU workers in slice"),
		},
		"multi-slice worker group with all workers created": {
			// should always assign Pod to TPU_WORKER_ID=0 in a new slice
			sliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(4)}: []int{0, 1, 2, 3},
				slice{"test-cluster", "test-group", "test-namespace", 2, int32(4)}: []int{0, 1, 2, 3},
			},
			podSlice:            slice{"test-cluster", "test-group", "test-namespace", 3, int32(4)},
			replicaIndex:        3,
			expectedTPUWorkerID: 0,
		},
	}

	// validate getNextWorkerID() returns the expected TPU_WORKER ID for different sliceToTPUHosts
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			workerID, err := getNextWorkerID(tc.sliceToTPUHosts, tc.podSlice, "test-namespace", tc.replicaIndex)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedTPUWorkerID, workerID)
		})
	}
}

func Test_ContainerRequestingTPUs(t *testing.T) {
	tests := map[string]struct {
		testPod      *corev1.Pod
		numPods      int
		requestsTPUs bool
	}{
		"Check for containerRequestingTPUs in CPU pods": {
			// no TPUs requested - should all be false
			testPod:      getTestCPUWorker("test-cluster", "test-group", "test-namespace"),
			numPods:      4,
			requestsTPUs: false,
		},
		"Check for containerRequestingTPUs in TPU pods": {
			// TPUs requested - should all be true for worker pod containers
			testPod:      getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x2", "4"),
			numPods:      4,
			requestsTPUs: true,
		},
	}

	// check containerRequestingTPUs returns true when a container requests google.com/tpu resources
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			testPods := getTestPods(tc.testPod, "test-cluster", "test-namespace", tc.numPods)
			workerPodsChecked := 0
			for _, pod := range testPods {
				if pod.Labels[utils.RayNodeTypeLabelKey] == string(rayv1.WorkerNode) {
					workerPodsChecked++
					assert.Equal(t, tc.requestsTPUs, containerRequestingTPUs(pod.Spec.Containers...))
				}
			}
			assert.Equal(t, tc.numPods, workerPodsChecked)
		})
	}
}

func Test_GetNumTPUHostsFromTopology(t *testing.T) {
	tests := map[string]struct {
		topology      string
		chipsPerHost  int64
		expectedHosts int32
		expectedError error
	}{
		"getNumTPUHostsFromTopology with empty topology": {
			// empty gke-tpu-topology - returns error
			topology:      "",
			expectedHosts: int32(0),
			expectedError: errors.New("TPU topology not specified"),
		},
		"getNumTPUHostsFromTopology with v4 2x2x1 topology": {
			// v4 - 2x2x1, 4 chips per host, should return 1 TPU VM
			topology:      "2x2x1",
			expectedHosts: int32(1),
			chipsPerHost:  int64(4),
		},
		"getNumTPUHostsFromTopology with v4 2x2x4 topology": {
			// v4 - 2x2x4, 4 chips per host, should return 4 TPU VMs
			topology:      "2x2x4",
			expectedHosts: int32(4),
			chipsPerHost:  int64(4),
		},
		"getNumTPUHostsFromTopology with v5litepod-4 2x4 topology": {
			// v5e - 2x4 and 4 chips per VM, should return 2 TPU VMs
			topology:      "2x4",
			expectedHosts: int32(2),
			chipsPerHost:  int64(4),
		},
		"getNumTPUHostsFromTopology with v5litepod-8 2x4 topology": {
			// v5e - 2x4 and 8 chips per VM, should return 1 TPU VM
			topology:      "2x4",
			expectedHosts: int32(1),
			chipsPerHost:  int64(8),
		},
		"getNumTPUHostsFromTopology with v5litepod-16 4x4 topology": {
			// v5e - 4x4 and 4 chips per VM, should return 4 TPU VMs
			topology:      "4x4",
			expectedHosts: int32(4),
			chipsPerHost:  int64(4),
		},
	}

	// validate that getNumTPUHostsFromTopology returns the expected # TPU VM Hosts for varying TPU podslice types
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			vms, err := getNumTPUHostsFromTopology("test-cluster", "test-group", "test-namespace", tc.topology, tc.chipsPerHost)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedHosts, vms)
			}
		})
	}
}

func Test_GetNumTPUChipsRequested(t *testing.T) {
	// Helper to create a container with specific TPU request/limit.
	makeContainer := func(name string, req, lim string) corev1.Container {
		c := corev1.Container{Name: name, Resources: corev1.ResourceRequirements{}}
		if req != "" {
			c.Resources.Requests = corev1.ResourceList{"google.com/tpu": resource.MustParse(req)}
		}
		if lim != "" {
			c.Resources.Limits = corev1.ResourceList{"google.com/tpu": resource.MustParse(lim)}
		}
		return c
	}

	tests := map[string]struct {
		containers       []corev1.Container
		expectedNumChips int64
	}{
		"Single container, no TPUs": {
			// doesn't request TPUs - returns 0
			containers: []corev1.Container{
				makeContainer("c1", "0", "0"),
			},
			expectedNumChips: 0,
		},
		"Single container, explicit Request": {
			// includes standard TPU request of 4 chips
			containers: []corev1.Container{
				makeContainer("c1", "4", "4"),
			},
			expectedNumChips: 4,
		},
		"Single container, only TPU limit specified": {
			// includes TPU limits but omits request - defaults to limit value
			containers: []corev1.Container{
				makeContainer("c1", "", "4"),
			},
			expectedNumChips: 4,
		},
		"Multiple containers with TPU requests": {
			containers: []corev1.Container{
				makeContainer("c1", "2", "2"),
				makeContainer("c2", "2", "2"),
			},
			expectedNumChips: 4,
		},
		"Multiple containers with TPU limits": {
			containers: []corev1.Container{
				makeContainer("c1", "1", "4"), // Request takes precedence over limit
				makeContainer("c2", "", "2"),  // Request defaults to limit
			},
			expectedNumChips: 3,
		},
		"Multiple containers with TPU and non-TPU": {
			containers: []corev1.Container{
				makeContainer("c1", "4", "4"),
				{Name: "sidecar", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{"cpu": resource.MustParse("1")},
				}},
			},
			expectedNumChips: 4,
		},
	}

	// validate that getNumTPUChipsRequested correctly returns the number of TPU chips requested per Pod container
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chips := getNumTPUChipsRequested(tc.containers...)
			assert.Equal(t, tc.expectedNumChips, chips)
		})
	}
}

func Test_ExtractPod(t *testing.T) {
	tests := map[string]struct {
		testPod       *corev1.Pod
		expectedKind  string
		expectedError error
	}{
		"extractPod with wrong admissionRequest Kind": {
			// should return an error since Kind != Pod
			testPod:       getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			expectedKind:  "RayCluster",
			expectedError: errors.New("Expected Pod but got RayCluster"),
		},
		"extractPod with admissionRequest Kind == Pod": {
			// should successfully unmarshal the Pod object
			testPod:      getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			expectedKind: "Pod",
		},
	}

	// validate that extractPod correctly unmarshals admissionReview object
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// set up admissionReview object
			admissionReview := getTestAdmissionReview(tc.expectedKind, "CREATE")
			jsonPod, _ := json.Marshal(tc.testPod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = tc.testPod

			// set Request Kind
			admissionReview.Request.Kind.Kind = tc.expectedKind

			actualPod, err := extractPod(admissionReview)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				// jsons don't match exactly after marshal -> unmarshal so just check fields
				assert.Equal(t, tc.testPod.Name, actualPod.Name)
				assert.Equal(t, tc.testPod.Namespace, actualPod.Namespace)
			}
		})
	}
}

func Test_ExtractRayCluster(t *testing.T) {
	tests := map[string]struct {
		testRayCluster *rayv1.RayCluster
		expectedKind   string
		expectedError  error
	}{
		"extractRayCluster with wrong admissionRequest Kind": {
			// should return an error since Kind != RayCluster
			testRayCluster: getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(1), 1, "0", "", "", false),
			expectedKind:   "Pod",
			expectedError:  errors.New("Expected RayCluster but got Pod"),
		},
		"extractRayCluster with admissionRequest Kind == RayCluster": {
			// should successfully unmarshal the RayCluster object
			testRayCluster: getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(1), 1, "0", "", "", false),
			expectedKind:   "RayCluster",
		},
	}

	// validate that extractRayCluster correctly unmarshals admissionReview object
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// set up admissionReview object
			admissionReview := getTestAdmissionReview(tc.expectedKind, "CREATE")
			jsonRayCluster, _ := json.Marshal(tc.testRayCluster)
			admissionReview.Request.Object.Raw = jsonRayCluster
			admissionReview.Request.Object.Object = tc.testRayCluster

			// set Request Kind
			admissionReview.Request.Kind.Kind = tc.expectedKind

			actualRayCluster, err := extractRayCluster(admissionReview)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				// jsons don't match exactly after marshal -> unmarshal so just check fields
				assert.Equal(t, tc.testRayCluster.Name, actualRayCluster.Name)
				// assert.Equal(t, tc.testRayCluster.Spec.WorkerGroupSpecs, actualRayCluster.Spec.WorkerGroupSpecs)
			}
		})
	}
}

func Test_GenDNSHostnames(t *testing.T) {
	tests := map[string]struct {
		clusterName       string
		replicaIndex      int
		numOfHosts        int32
		expectedHostnames string
		expectedError     error
	}{
		"genDNSHostnames with NumOfHosts == 0": {
			// a workergroup can't have NumOfHosts set to 0 so this should error out
			clusterName:   "test-cluster",
			replicaIndex:  0,
			numOfHosts:    int32(0),
			expectedError: errors.New("workerGroupSpec NumOfHosts not set"),
		},
		"genDNSHostnames with NumOfHosts == 1": {
			// Single-host worker group, should return a single DNS hostname. This function will
			// never be called for single-host groups, but we don't necessarily want it to error if it does.
			clusterName:       "test-cluster",
			replicaIndex:      0,
			numOfHosts:        int32(1),
			expectedHostnames: fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 0, "test-cluster", utils.HeadlessServiceSuffix),
		},
		"genDNSHostnames with NumOfHosts > 1": {
			// multi-host worker group, should return a string list of DNS hostnames for the given replica
			clusterName:  "test-cluster",
			replicaIndex: 1,
			numOfHosts:   int32(4),
			expectedHostnames: strings.Join([]string{fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
		},
		"genDNSHostnames with long RayCluster name": {
			// Multi-host worker group in a RayCluster with a name that will be truncated
			clusterName:  "extremely-long-raycluster-name-to-be-truncated",
			replicaIndex: 1,
			numOfHosts:   int32(2),
			expectedHostnames: strings.Join([]string{fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 0, "mely-long-raycluster-name-to-be-truncated", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 1, "mely-long-raycluster-name-to-be-truncated", utils.HeadlessServiceSuffix),
			}, ","),
		},
	}

	// validate that genDNSHostnames correctly returns a string list of DNS addressable hostnames
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			hostnames, err := genDNSHostnames(tc.numOfHosts, "test-group", tc.clusterName, "test-namespace", tc.replicaIndex)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedHostnames, hostnames)
			}
		})
	}
}

func Test_InjectHostnames(t *testing.T) {
	tests := map[string]struct {
		clusterName       string
		groupName         string
		expectedHostnames string
	}{
		"injectHostnames for multi-host worker group": {
			// Should create a patch to set TPU_WORKER_HOSTNAMES for all hosts.
			// This function is only called for multi-host TPU worker groups.
			clusterName: "test-cluster",
			groupName:   "test-group-name",
			expectedHostnames: strings.Join([]string{fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
		},
		"injectHostnames for multi-host worker group with truncated service name": {
			// Should create a patch to set the TPU_WORKER_HOSTNAMES for all hosts, with the
			// correct subdomain truncated to match the created service name.
			clusterName: "really-really-extremely-long-test-raycluster-name",
			groupName:   "test-group-name",
			expectedHostnames: strings.Join([]string{fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 0, "eally-extremely-long-test-raycluster-name", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 1, "eally-extremely-long-test-raycluster-name", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 2, "eally-extremely-long-test-raycluster-name", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 3, "eally-extremely-long-test-raycluster-name", utils.HeadlessServiceSuffix),
			}, ","),
		},
	}

	// check that valid TPU_WORKER_HOSTNAMES are injected into the Pod
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			testPod := getTestTPUWorker(tc.clusterName, tc.groupName, "test-namespace", "tpu-v4-podslice", "2x2x2", "4")
			expectedEnv := []corev1.EnvVar{corev1.EnvVar{Name: "TPU_WORKER_HOSTNAMES", Value: tc.expectedHostnames}}
			patches := []patch{}
			injectHostnames(tc.clusterName, tc.expectedHostnames, "/spec/containers/0/env", testPod.Spec.Containers[0], &patches, false)
			// check hostnames patch
			assert.Equal(t, "/spec/containers/0/env", patches[0]["path"])
			assert.Equal(t, expectedEnv, patches[0]["value"])
		})
	}
}

func Test_InjectTorchTpuEnvsIfNeeded(t *testing.T) {
	tests := map[string]struct {
		clusterName       string
		groupName         string
		topology          string
		accelerator       string
		hostnames         string
		initialEnv        []corev1.EnvVar
		expectedTopology  string
		expectedAddresses string
		expectError       bool
	}{
		"injectTorchTpuEnvs for multi-host v4": {
			clusterName:       "test-cluster",
			groupName:         "test-group",
			topology:          "2x2x2",
			accelerator:       "tpu-v4-podslice",
			hostnames:         "test-group-0-0.test-cluster-headless,test-group-0-1.test-cluster-headless,test-group-0-2.test-cluster-headless,test-group-0-3.test-cluster-headless,test-group-0-4.test-cluster-headless,test-group-0-5.test-cluster-headless,test-group-0-6.test-cluster-headless,test-group-0-7.test-cluster-headless",
			expectedTopology:  "2,2,2",
			expectedAddresses: "test-group-0-0.test-cluster-headless:8471,test-group-0-1.test-cluster-headless:8471,test-group-0-2.test-cluster-headless:8471,test-group-0-3.test-cluster-headless:8471,test-group-0-4.test-cluster-headless:8471,test-group-0-5.test-cluster-headless:8471,test-group-0-6.test-cluster-headless:8471,test-group-0-7.test-cluster-headless:8471",
		},
		"injectTorchTpuEnvs for multi-host v7x": {
			clusterName:       "test-cluster",
			groupName:         "test-group",
			topology:          "2x2x2",
			accelerator:       "tpu7x",
			hostnames:         "test-group-0-0.test-cluster-headless,test-group-0-1.test-cluster-headless,test-group-0-2.test-cluster-headless,test-group-0-3.test-cluster-headless,test-group-0-4.test-cluster-headless,test-group-0-5.test-cluster-headless,test-group-0-6.test-cluster-headless,test-group-0-7.test-cluster-headless",
			expectedTopology:  "2,2,2,2",
			expectedAddresses: "test-group-0-0.test-cluster-headless:8471,test-group-0-0.test-cluster-headless:8472,test-group-0-1.test-cluster-headless:8471,test-group-0-1.test-cluster-headless:8472,test-group-0-2.test-cluster-headless:8471,test-group-0-2.test-cluster-headless:8472,test-group-0-3.test-cluster-headless:8471,test-group-0-3.test-cluster-headless:8472,test-group-0-4.test-cluster-headless:8471,test-group-0-4.test-cluster-headless:8472,test-group-0-5.test-cluster-headless:8471,test-group-0-5.test-cluster-headless:8472,test-group-0-6.test-cluster-headless:8471,test-group-0-6.test-cluster-headless:8472,test-group-0-7.test-cluster-headless:8471,test-group-0-7.test-cluster-headless:8472",
		},
		"injectTorchTpuEnvs for single-host": {
			clusterName:       "test-cluster",
			groupName:         "test-group",
			topology:          "2x2x1",
			accelerator:       "tpu-v4-podslice",
			hostnames:         "localhost",
			expectedTopology:  "2,2,1",
			expectedAddresses: "localhost:8471,localhost:8472,localhost:8473,localhost:8474",
		},
		"skip injection if TORCH_TPU_TOPOLOGY already exists": {
			clusterName:      "test-cluster",
			groupName:        "test-group",
			topology:         "2x2x2",
			accelerator:      "tpu-v4-podslice",
			hostnames:        "test-group-0-0.test-cluster-headless,test-group-0-1.test-cluster-headless",
			initialEnv:       []corev1.EnvVar{{Name: "TORCH_TPU_TOPOLOGY", Value: "already-set"}},
			expectedTopology: "", // No patch expected
		},
		"fail on invalid topology": {
			clusterName: "test-cluster",
			groupName:   "test-group",
			topology:    "invalid",
			accelerator: "tpu-v4-podslice",
			hostnames:   "test-group-0-0.test-cluster-headless",
			expectError: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			testPod := getTestTPUWorker(tc.clusterName, tc.groupName, "test-namespace", tc.accelerator, tc.topology, "4")
			if tc.initialEnv != nil {
				testPod.Spec.Containers[0].Env = tc.initialEnv
			}
			patches := []patch{}

			_, err := injectTorchTpuEnvsIfNeeded(tc.hostnames, tc.topology, testPod.Spec.Containers[0], "/spec/containers/0/env", &patches, len(testPod.Spec.Containers[0].Env) > 0, strings.HasPrefix(tc.accelerator, "tpu7x"))

			if tc.expectError {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)

			if tc.expectedTopology != "" {
				if assert.GreaterOrEqual(t, len(patches), 2) {
					// Check TOPOLOGY patch
					assert.Equal(t, "/spec/containers/0/env", patches[0]["path"])
					expectedTopoEnv := []corev1.EnvVar{{Name: "TORCH_TPU_TOPOLOGY", Value: tc.expectedTopology}}
					assert.Equal(t, expectedTopoEnv, patches[0]["value"])

					// Check SLICEBUILDER_ADDRESSES patch
					assert.Equal(t, "/spec/containers/0/env/-", patches[1]["path"])
					expectedAddrEnv := corev1.EnvVar{Name: "TORCH_TPU_SLICEBUILDER_ADDRESSES", Value: tc.expectedAddresses}
					assert.Equal(t, expectedAddrEnv, patches[1]["value"])
				}
			} else {
				assert.Equal(t, 0, len(patches), "Expected no patches")
			}
		})
	}
}

func Test_InjectSubdomain(t *testing.T) {
	tests := map[string]struct {
		clusterName       string
		expectedSubdomain string
	}{
		"injectSubdomain sets correct headless service name": {
			clusterName:       "test-cluster",
			expectedSubdomain: fmt.Sprintf("%s-%s", "test-cluster", utils.HeadlessServiceSuffix),
		},
		"injectSubdomain handles truncated service name": {
			clusterName:       "really-really-extremely-long-test-raycluster-name",
			expectedSubdomain: fmt.Sprintf("%s-%s", "eally-extremely-long-test-raycluster-name", utils.HeadlessServiceSuffix),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			patches := []patch{}
			injectSubdomain(tc.clusterName, &patches)

			// verify that the subdomain is injected correctly
			assert.Len(t, patches, 1)
			assert.Equal(t, "/spec/subdomain", patches[0]["path"])
			assert.Equal(t, tc.expectedSubdomain, patches[0]["value"])
		})
	}
}

func Test_InjectReplicaLabel(t *testing.T) {
	tests := map[string]struct {
		replicaIndex         int
		groupName            string
		expectedReplicaLabel string
	}{
		"injectReplicaLabel with replicaIndex 0": {
			// should create a patch to set the replicaIndex label with {$WORKER_GROUP_NAME-$REPLICA_INDEX}
			replicaIndex:         0,
			groupName:            "test-group-name",
			expectedReplicaLabel: "test-group-name-0",
		},
	}

	// validate that injectReplicaLabel creates a patch with a valid replicaIndex label
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			expectedPatches := []patch{}
			injectReplicaLabel("test-cluster", "test-namespace", tc.replicaIndex, tc.groupName, &expectedPatches)
			assert.Equal(t, "/metadata/labels/replicaIndex", expectedPatches[0]["path"])
			assert.Equal(t, tc.expectedReplicaLabel, expectedPatches[0]["value"])
		})
	}
}

func Test_InjectAffinity(t *testing.T) {
	// Prepare a pod with native KubeRay indexing labels
	nativePod := getTestTPUWorker("test-cluster", "test-group-name", "test-namespace", "tpu-v4-podslice", "2x2x1", "4")
	nativePod.Labels[utils.RayWorkerReplicaIndexKey] = "0"
	nativePod.Labels[utils.RayHostIndexKey] = "0"
	nativePod.Labels[utils.RayWorkerReplicaNameKey] = "test-group-name-xh3hf"

	tests := map[string]struct {
		testPod              *corev1.Pod
		replicaIndex         int
		groupName            string
		expectedLabelKey     string
		expectedLabelValue   string
		expectedClusterLabel string
	}{
		"injectAffinity with legacy replicaIndex and cluster labels": {
			testPod:              getTestTPUWorker("test-cluster", "test-group-name", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			replicaIndex:         0,
			groupName:            "test-group-name",
			expectedLabelKey:     legacyReplicaIndexLabelKey,
			expectedLabelValue:   "test-group-name-0",
			expectedClusterLabel: "test-cluster",
		},
		"injectAffinity with KubeRay native labels": {
			testPod:              nativePod,
			replicaIndex:         0,
			groupName:            "test-group-name",
			expectedLabelKey:     utils.RayWorkerReplicaNameKey,
			expectedLabelValue:   "test-group-name-xh3hf",
			expectedClusterLabel: "test-cluster",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var patches []patch
			tpuWebhookServer := NewTPUWebhookServer(nil, setupNodeInformer())
			tpuWebhookServer.injectAffinity(tc.testPod, tc.replicaIndex, 2, tc.groupName, &patches)

			assert.Len(t, patches, 1)
			assert.Equal(t, "/spec/affinity", patches[0]["path"])

			affinity := patches[0]["value"].(corev1.Affinity)

			// Validate PodAffinity is injected with expected label selectors
			podAffinityTerms := affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			podMatchExprs := map[string]metav1.LabelSelectorRequirement{}
			for _, expr := range podAffinityTerms[0].LabelSelector.MatchExpressions {
				podMatchExprs[expr.Key] = expr
			}
			assert.Equal(t, metav1.LabelSelectorOpIn, podMatchExprs[tc.expectedLabelKey].Operator)
			assert.Equal(t, []string{tc.expectedLabelValue}, podMatchExprs[tc.expectedLabelKey].Values)
			assert.Equal(t, metav1.LabelSelectorOpIn, podMatchExprs[utils.RayClusterLabelKey].Operator)
			assert.Equal(t, []string{tc.expectedClusterLabel}, podMatchExprs[utils.RayClusterLabelKey].Values)

			// Validate PodAntiAffinity is injected with expected label selectors
			podAntiAffinityTerms := affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			assert.Len(t, podAntiAffinityTerms, 2, "Expected exactly 2 anti-affinity terms")

			// Anti-affinity for Pods of same cluster but different replica name/index
			term0MatchExprs := map[string]metav1.LabelSelectorRequirement{}
			for _, expr := range podAntiAffinityTerms[0].LabelSelector.MatchExpressions {
				term0MatchExprs[expr.Key] = expr
			}
			assert.Equal(t, metav1.LabelSelectorOpNotIn, term0MatchExprs[tc.expectedLabelKey].Operator)
			assert.Equal(t, []string{tc.expectedLabelValue}, term0MatchExprs[tc.expectedLabelKey].Values)
			assert.Equal(t, metav1.LabelSelectorOpIn, term0MatchExprs[utils.RayClusterLabelKey].Operator)
			assert.Equal(t, []string{tc.expectedClusterLabel}, term0MatchExprs[utils.RayClusterLabelKey].Values)

			// Anti-affinity for Pods of different cluster when replica name/index exists
			term1MatchExprs := map[string]metav1.LabelSelectorRequirement{}
			for _, expr := range podAntiAffinityTerms[1].LabelSelector.MatchExpressions {
				term1MatchExprs[expr.Key] = expr
			}
			assert.Equal(t, metav1.LabelSelectorOpExists, term1MatchExprs[tc.expectedLabelKey].Operator)
			assert.Equal(t, metav1.LabelSelectorOpNotIn, term1MatchExprs[utils.RayClusterLabelKey].Operator)
			assert.Equal(t, []string{tc.expectedClusterLabel}, term1MatchExprs[utils.RayClusterLabelKey].Values)
			assert.NotNil(t, podAntiAffinityTerms[1].NamespaceSelector)
		})
	}
}

func Test_InjectAffinity_Merging(t *testing.T) {
	clusterName := "test-cluster"
	workerGroupName := "tpu-group"
	replicaIndex := 1
	topologyKey := gceTopologySubblockLabel

	// Pod with existing affinity
	pod := getTestTPUWorker(clusterName, workerGroupName, "default", "tpu-v4-podslice", "2x2x1", "4")
	pod.Spec.Affinity = &corev1.Affinity{
		PodAffinity: &corev1.PodAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "existing-key",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"existing-value"},
							},
						},
					},
					TopologyKey: topologyKey,
				},
			},
		},
	}

	var patches []patch
	tpuWebhookServer := NewTPUWebhookServer(nil, setupNodeInformer())
	tpuWebhookServer.injectAffinity(pod, replicaIndex, 2, workerGroupName, &patches)

	assert.Equal(t, 1, len(patches))
	affinityPatch := patches[0]["value"].(corev1.Affinity)

	// Check if existing affinity is preserved
	assert.Equal(t, 2, len(affinityPatch.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution))
	assert.Equal(t, "existing-key", affinityPatch.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchExpressions[0].Key)

	// Check if new affinity uses the same topologyKey
	assert.Equal(t, topologyKey, affinityPatch.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[1].TopologyKey)

	// Check if anti-affinity also uses the same topologyKey
	assert.Equal(t, 2, len(affinityPatch.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution))
	assert.Equal(t, topologyKey, affinityPatch.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].TopologyKey)
	assert.Equal(t, topologyKey, affinityPatch.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[1].TopologyKey)
}

func Test_CheckWorkersMatchTopology(t *testing.T) {
	tests := map[string]struct {
		expectedNumOfHosts  int32
		expectedAccelerator string
		expectedTopology    string
		expectedTPUChips    string
		missingContainers   bool
		expectedError       error
		workersMatch        bool
	}{
		"checkWorkersMatchTopology NumOfHosts == 0": {
			// returns false and an error
			expectedNumOfHosts: 0,
			expectedTPUChips:   "0",
			expectedError:      errors.New("workerGroupSpec NumOfHosts not set"),
			workersMatch:       false,
		},
		"checkWorkersMatchTopology WorkerGroup containers missing": {
			// containers == nil, returns false and an error
			missingContainers:  true,
			expectedNumOfHosts: 1,
			expectedTPUChips:   "0",
			expectedError:      errors.New("Container path not specified"),
			workersMatch:       false,
		},
		"checkWorkersMatchTopology missing topology nodeSelector": {
			// topology not set, returns false and an error
			expectedNumOfHosts: 1,
			expectedTopology:   "",
			expectedTPUChips:   "4",
			expectedError:      errors.New("TPU topology not specified"),
			workersMatch:       false,
		},
		"checkWorkersMatchTopology NumOfHosts not equal to specified topology": {
			// topology does not match NumOfHosts, returns false
			expectedNumOfHosts:  1,
			expectedAccelerator: "tpu-v4-podslice",
			expectedTopology:    "2x2x2",
			expectedTPUChips:    "4",
			workersMatch:        false,
		},
		"checkWorkersMatchTopology v4 single-host NumOfHosts equal to specified topology": {
			// topology matches NumOfHosts, returns true
			expectedNumOfHosts:  1,
			expectedAccelerator: "tpu-v4-podslice",
			expectedTopology:    "2x2x1",
			expectedTPUChips:    "4",
			workersMatch:        true,
		},
		"checkWorkersMatchTopology v4 multi-host NumOfHosts equal to specified topology": {
			// topology matches NumOfHosts, returns true
			expectedNumOfHosts:  4,
			expectedAccelerator: "tpu-v4-podslice",
			expectedTopology:    "2x2x4",
			expectedTPUChips:    "4",
			workersMatch:        true,
		},
		"checkWorkersMatchTopology v5 single-host NumOfHosts equal to specified topology": {
			// topology matches NumOfHosts, returns true
			expectedNumOfHosts:  1,
			expectedAccelerator: "tpu-v5-lite-device",
			expectedTopology:    "2x4",
			expectedTPUChips:    "8",
			workersMatch:        true,
		},
		"checkWorkersMatchTopology v5 multi-host NumOfHosts equal to specified topology": {
			// topology matches NumOfHosts, returns true
			expectedNumOfHosts:  2,
			expectedAccelerator: "tpu-v5-lite-device",
			expectedTopology:    "2x4",
			expectedTPUChips:    "4",
			workersMatch:        true,
		},
	}

	// validate checkWorkersMatchTopology returns true only when NumOfHosts == # TPU VMs specified by topology
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// set up worker group object for test
			workerGroupSpec := getTestTPUWorkerGroup("test-group", tc.expectedNumOfHosts, 1, tc.expectedAccelerator, tc.expectedTopology, tc.expectedTPUChips)
			if tc.missingContainers {
				workerGroupSpec.Template.Spec.Containers = nil
			}

			workersMatchTopology, err := checkWorkersMatchTopology("test-cluster", "test-namespace", *workerGroupSpec)

			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.workersMatch, workersMatchTopology)
		})
	}
}

func Test_CheckWorkersMatchTopology_Subslice(t *testing.T) {
	// WorkerGroupSpec with 4x4 topology in nodeSelector, but 2x4 in subslice annotation.
	// 2x4 with 4 chips per host = 8 chips total / 4 chips per host = 2 hosts.
	workerGroupSpec := getTestTPUWorkerGroup("tpu-group", 2, 1, "tpu-v6e-slice", "4x4", "4")
	if workerGroupSpec.Template.Annotations == nil {
		workerGroupSpec.Template.Annotations = make(map[string]string)
	}
	workerGroupSpec.Template.Annotations[tpuSubsliceTopologyAnnotation] = "2x4"

	// Should match because it prefers the 2x4 subslice annotation.
	workersMatch, err := checkWorkersMatchTopology("test-cluster", "default", *workerGroupSpec)
	assert.NoError(t, err)
	assert.True(t, workersMatch)
}

func Test_ValidateRayCluster(t *testing.T) {
	tests := map[string]struct {
		rayCluster          *rayv1.RayCluster
		missingWorkerGroups bool
		expectedResponse    *admissionv1.AdmissionResponse
		expectedAllowed     bool
		expectedResult      *metav1.Status
	}{
		"validateRayCluster no workerGroupSpecs": {
			// doesn't create any workergroups, pass-through
			rayCluster:          getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(1), 1, "0", "", "", false),
			missingWorkerGroups: true,
			expectedAllowed:     true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
		"validateRayCluster no TPUs requested": {
			// doesn't request TPUs, pass-through
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(1), 1, "0", "", "", false),
			expectedAllowed: true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
		"validateRayCluster worker group spec not compatible with gke-tpu-topology": {
			// request TPUs, workers don't match topology, return false
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(2), 1, "4", "tpu-v4-podslice", "2x2x1", false),
			expectedAllowed: false,
			expectedResult: &metav1.Status{
				Status:  "Failure",
				Message: "Number of workers in worker group not equal to specified topology",
			},
		},
		"validateRayCluster RayCluster with single-slice, single-host TPU worker group": {
			// request TPUs, workers match topology, return true
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(1), 1, "4", "tpu-v4-podslice", "2x2x1", false),
			expectedAllowed: true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
		"validateRayCluster RayCluster with single-slice, multi-host TPU worker group": {
			// request TPUs, workers match topology, return true
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(4), 1, "4", "tpu-v4-podslice", "2x2x4", false),
			expectedAllowed: true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
		"validateRayCluster RayCluster with multi-slice, single-host TPU worker group": {
			// request TPUs, workers match topology, return true
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(1), 4, "4", "tpu-v4-podslice", "2x2x1", false),
			expectedAllowed: true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
		"validateRayCluster RayCluster with multi-slice, multi-host TPU worker group": {
			// request TPUs, workers match topology, return true
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(4), 4, "4", "tpu-v4-podslice", "2x2x4", false),
			expectedAllowed: true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
		"validateRayCluster RayCluster with TPU and GPU worker groups": {
			// request TPUs, ignored GPU group, workers match topology, return true
			rayCluster:      getTestRayCluster("test-cluster", "test-group", "test-namespace", int32(4), 4, "4", "tpu-v4-podslice", "2x2x4", true),
			expectedAllowed: true,
			expectedResult: &metav1.Status{
				Status:  "Success",
				Message: "",
			},
		},
	}

	// check validateRayCluster
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// set up admissionReview object
			admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
			// set RayCluster worker group values
			if tc.missingWorkerGroups {
				tc.rayCluster.Spec.WorkerGroupSpecs = nil
			}
			jsonRayCluster, _ := json.Marshal(tc.rayCluster)
			admissionReview.Request.Object.Raw = jsonRayCluster
			admissionReview.Request.Object.Object = tc.rayCluster

			// test validateRayCluster admissionResponse output
			tpuWebhookServer := NewTPUWebhookServer(nil, setupNodeInformer())
			admissionResponse, err := tpuWebhookServer.validateRayCluster(admissionReview)
			assert.NoError(t, err)
			if admissionResponse != nil {
				assert.Equal(t, tc.expectedAllowed, admissionResponse.Allowed)
				assert.Equal(t, tc.expectedResult.Status, admissionResponse.Result.Status)
				assert.Equal(t, tc.expectedResult.Message, admissionResponse.Result.Message)
			}
		})
	}
}

func Test_GetEnvironmentVariable(t *testing.T) {
	// initialize test container object
	testTPUWorker := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4")
	podContainer := testTPUWorker.Spec.Containers[0].DeepCopy()
	workerID := corev1.EnvVar{
		Name:  "TPU_WORKER_ID",
		Value: "0",
	}
	workerName := corev1.EnvVar{
		Name:  "TPU_NAME",
		Value: fmt.Sprintf("%s-%d", "test-group", 0),
	}
	workerHostnames := corev1.EnvVar{
		Name:  "TPU_WORKER_HOSTNAMES",
		Value: fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 0, "test-cluster", utils.HeadlessServiceSuffix),
	}
	workerDevicePluginAddr := corev1.EnvVar{
		Name:  "TPU_DEVICE_PLUGIN_ADDR",
		Value: "$(TPU_DEVICE_PLUGIN_HOST_IP):2112",
	}
	emptyVar := corev1.EnvVar{
		Name:  "EMPTY_VAR",
		Value: "",
	}
	valueFromVar := corev1.EnvVar{
		Name: "VALUE_FROM_VAR",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "status.podIP",
			},
		},
	}
	podContainer.Env = []corev1.EnvVar{workerID, workerName, workerHostnames, workerDevicePluginAddr, emptyVar, valueFromVar}

	nilEnvContainer := podContainer.DeepCopy()
	nilEnvContainer.Env = nil

	emptyEnvContainer := podContainer.DeepCopy()
	emptyEnvContainer.Env = []corev1.EnvVar{}

	dupEnvContainer := podContainer.DeepCopy()
	dupEnvContainer.Env = []corev1.EnvVar{
		{Name: "TPU_WORKER_ID", Value: "0"},
		{Name: "OTHER_VAR", Value: "foo"},
		{Name: "TPU_WORKER_ID", Value: "1"},
	}

	tests := map[string]struct {
		variableName       string
		container          *corev1.Container
		expectedValue      string
		expectedIndex      int
		expectedValueExist bool
	}{
		"getEnvironmentVariable nil container.Env": {
			variableName:       "TPU_WORKER_ID",
			container:          nilEnvContainer,
			expectedValue:      "",
			expectedIndex:      -1,
			expectedValueExist: false,
		},
		"getEnvironmentVariable empty slice container.Env": {
			variableName:       "TPU_WORKER_ID",
			container:          emptyEnvContainer,
			expectedValue:      "",
			expectedIndex:      -1,
			expectedValueExist: false,
		},
		"getEnvironmentVariable duplicate returns last entry": {
			variableName:       "TPU_WORKER_ID",
			container:          dupEnvContainer,
			expectedValue:      "1",
			expectedIndex:      2,
			expectedValueExist: true,
		},
		"getEnvironmentVariable TPU_WORKER_ID": {
			// returns TPU_WORKER_ID env var value
			variableName:       "TPU_WORKER_ID",
			container:          podContainer,
			expectedValue:      "0",
			expectedIndex:      0,
			expectedValueExist: true,
		},
		"getEnvironmentVariable TPU_NAME": {
			// returns TPU_NAME env var value
			variableName:       "TPU_NAME",
			container:          podContainer,
			expectedValue:      fmt.Sprintf("%s-%d", "test-group", 0),
			expectedIndex:      1,
			expectedValueExist: true,
		},
		"getEnvironmentVariable TPU_WORKER_HOSTNAMES": {
			// returns TPU_WORKER_HOSTNAMES env var value
			variableName:       "TPU_WORKER_HOSTNAMES",
			container:          podContainer,
			expectedValue:      fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 0, "test-cluster", utils.HeadlessServiceSuffix),
			expectedIndex:      2,
			expectedValueExist: true,
		},
		"getEnvironmentVariable TPU_DEVICE_PLUGIN_HOST_IP": {
			// returns TPU_DEVICE_PLUGIN_HOST_IP env var check
			variableName:       "TPU_DEVICE_PLUGIN_HOST_IP",
			container:          podContainer,
			expectedValue:      "",
			expectedIndex:      -1,
			expectedValueExist: false,
		},
		"getEnvironmentVariable TPU_DEVICE_PLUGIN_ADDR": {
			variableName:       "TPU_DEVICE_PLUGIN_ADDR",
			container:          podContainer,
			expectedValue:      "$(TPU_DEVICE_PLUGIN_HOST_IP):2112",
			expectedIndex:      3,
			expectedValueExist: true,
		},
		"getEnvironmentVariable empty value": {
			variableName:       "EMPTY_VAR",
			container:          podContainer,
			expectedValue:      "",
			expectedIndex:      4,
			expectedValueExist: true,
		},
		"getEnvironmentVariable valueFrom": {
			variableName:       "VALUE_FROM_VAR",
			container:          podContainer,
			expectedValue:      "",
			expectedIndex:      5,
			expectedValueExist: true,
		},
	}

	// validate getEnvironmentVariable returns correct env var value from Pod container
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			varValue, varIndex, exists := getEnvironmentVariable(tc.variableName, *tc.container)
			assert.Equal(t, tc.expectedValue, varValue)
			assert.Equal(t, tc.expectedIndex, varIndex)
			assert.Equal(t, tc.expectedValueExist, exists)
		})
	}
}

func Test_ValidateRayCluster_AmbiguousSubslice(t *testing.T) {
	// Mock nodes: only single hosts
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
				Labels: map[string]string{
					gkeNodePoolLabel:         "tpu-pool",
					gceTopologyBlockLabel:    "block-1",
					gceTopologySubblockLabel: "subblock-1",
					gceTopologyHostLabel:     "host-1",
					gkeTPUAcceleratorLabel:   "tpu-v4-podslice",
					tpuTopologyLabel:         "2x2x1",
					"tpu-type":               "v4",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-2",
				Labels: map[string]string{
					gkeNodePoolLabel:         "tpu-pool",
					gceTopologyBlockLabel:    "block-2",
					gceTopologySubblockLabel: "subblock-2",
					gceTopologyHostLabel:     "host-2",
					gkeTPUAcceleratorLabel:   "tpu-v4-podslice",
					tpuTopologyLabel:         "2x2x1",
					"tpu-type":               "v4",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-3",
				Labels: map[string]string{
					gkeNodePoolLabel:         "tpu-pool",
					gceTopologyBlockLabel:    "block-3",
					gceTopologySubblockLabel: "subblock-3",
					gceTopologyHostLabel:     "host-3",
					gkeTPUAcceleratorLabel:   "tpu-v4-podslice",
					tpuTopologyLabel:         "2x2x1",
					"tpu-type":               "v4",
				},
			},
		},
	}

	// RayCluster requesting 2 hosts in subslice, but nodes are spread across blocks/subblocks
	// 2x2x1 = 4 chips. With 2 chips per host, expectedHosts = 2.
	rayCluster := getTestRayCluster("test-cluster", "tpu-group", "default", 2, 1, "2", "tpu-v4-podslice", "2x2x1", false)
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		tpuSubsliceTopologyAnnotation: "2x2x1",
	}
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector["tpu-type"] = "v4"

	nodeLister := setupNodeInformer(nodes...)
	tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

	admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
	jsonRayCluster, _ := json.Marshal(rayCluster)
	admissionReview.Request.Object.Raw = jsonRayCluster
	admissionReview.Request.Object.Object = rayCluster

	resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
	assert.NoError(t, err)
	assert.False(t, resp.Allowed)
	assert.Equal(t, "ambiguous subslice: could not find affinity rule to schedule 2 hosts", resp.Result.Message)
}

func Test_ValidateRayCluster_SubsliceZeroNodesWarning(t *testing.T) {
	// RayCluster requesting 2 hosts in subslice, targeting nodes in a nodepool
	rayCluster := getTestRayCluster("test-cluster", "tpu-group", "default", 2, 1, "2", "tpu-v4-podslice", "2x2x1", false)
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		tpuSubsliceTopologyAnnotation: "2x2x1",
	}
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector = map[string]string{
		gkeNodePoolLabel: "empty-tpu-pool",
		tpuTopologyLabel: "2x2x2",
	}

	// No nodes are provisioned yet (scaled to 0)
	nodeLister := setupNodeInformer()
	tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

	admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
	jsonRayCluster, _ := json.Marshal(rayCluster)
	admissionReview.Request.Object.Raw = jsonRayCluster
	admissionReview.Request.Object.Object = rayCluster

	resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
	assert.NoError(t, err)
	assert.True(t, resp.Allowed)
	assert.Equal(t, "Success", resp.Result.Status)
	assert.Len(t, resp.Warnings, 1)
	assert.Contains(t, resp.Warnings[0], "targets zero nodes (cannot discover subslice affinity) and will need to be re-created after nodes are provisioned.")
}

func Test_ValidateRayCluster_SubsliceMissingParentTopology(t *testing.T) {
	// RayCluster requesting 2 hosts in subslice, but missing cloud.google.com/gke-tpu-topology in nodeSelector
	rayCluster := getTestRayCluster("test-cluster", "tpu-group", "default", 2, 1, "2", "tpu-v4-podslice", "2x2x1", false)
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		tpuSubsliceTopologyAnnotation: "2x2x1",
	}
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector = map[string]string{
		gkeNodePoolLabel: "empty-tpu-pool",
		// missing tpuTopologyLabel
	}

	nodeLister := setupNodeInformer()
	tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

	admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
	jsonRayCluster, _ := json.Marshal(rayCluster)
	admissionReview.Request.Object.Raw = jsonRayCluster
	admissionReview.Request.Object.Object = rayCluster

	resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
	assert.NoError(t, err)
	assert.False(t, resp.Allowed)
	assert.Equal(t, "Failure", resp.Result.Status)
	assert.Contains(t, resp.Result.Message, "must specify parent topology")
}

func Test_ValidateRayCluster_SubsliceMissingTopologyInfo(t *testing.T) {
	// RayCluster requesting 2 hosts in subslice, targeting nodes in a nodepool that do not have topology labels.
	rayCluster := getTestRayCluster("test-cluster", "tpu-group", "default", 2, 1, "2", "tpu7x", "2x2x1", false)
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		tpuSubsliceTopologyAnnotation: "2x2x1",
	}
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector = map[string]string{
		gkeNodePoolLabel:       "tpu-pool",
		tpuTopologyLabel:       "2x2x2",
		gkeTPUAcceleratorLabel: "tpu7x",
	}

	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
				Labels: map[string]string{
					gkeNodePoolLabel:       "tpu-pool",
					tpuTopologyLabel:       "2x2x2",
					gkeTPUAcceleratorLabel: "tpu7x",
				},
			},
		},
	}

	nodeLister := setupNodeInformer(nodes...)
	tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

	admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
	jsonRayCluster, _ := json.Marshal(rayCluster)
	admissionReview.Request.Object.Raw = jsonRayCluster
	admissionReview.Request.Object.Object = rayCluster

	resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
	assert.NoError(t, err)
	assert.False(t, resp.Allowed)
	assert.Equal(t, "Failure", resp.Result.Status)
	assert.Contains(t, resp.Result.Message, "cannot subslice TPU type \"tpu7x\" without Dynamic Slicing")
}

func Test_ValidateRayCluster_SubsliceFailureHaltsImmediately(t *testing.T) {
	// Mock nodes: only single hosts of size 1, so requesting 2 hosts is ambiguous/fails
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
				Labels: map[string]string{
					gkeNodePoolLabel:       "tpu-pool",
					gceTopologyHostLabel:   "host-1",
					gkeTPUAcceleratorLabel: "tpu-v4-podslice",
					tpuTopologyLabel:       "2x2x1",
					"tpu-type":             "v4",
				},
			},
		},
	}

	// RayCluster with TWO worker groups:
	// Group 1: requests 2 hosts in subslice (should fail subslice affinity check with ambiguous subslice)
	// Group 2: requests 4 hosts, but topology nodeSelector does not match (fails workersMatchTopology check)
	rayCluster := getTestRayCluster("test-cluster", "tpu-group-1", "default", 2, 1, "2", "tpu-v4-podslice", "2x2x1", false)
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		tpuSubsliceTopologyAnnotation: "2x2x1",
	}
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector["tpu-type"] = "v4"

	// Add group 2 which fails the workersMatchTopology validation
	group2 := *getTestTPUWorkerGroup("tpu-group-2", 4, 1, "tpu-v4-podslice", "2x2x1", "4")
	rayCluster.Spec.WorkerGroupSpecs = append(rayCluster.Spec.WorkerGroupSpecs, group2)

	nodeLister := setupNodeInformer(nodes...)
	tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

	admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
	jsonRayCluster, _ := json.Marshal(rayCluster)
	admissionReview.Request.Object.Raw = jsonRayCluster
	admissionReview.Request.Object.Object = rayCluster

	resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
	assert.NoError(t, err)
	assert.False(t, resp.Allowed)
	assert.Equal(t, "Failure", resp.Result.Status)
	// Crucially, because we break immediately on Group 1's failure, the message should be Group 1's subslice failure,
	// NOT Group 2's worker topology mismatch error!
	assert.Equal(t, "ambiguous subslice: could not find affinity rule to schedule 2 hosts", resp.Result.Message)
}

func Test_ValidateRayCluster_SubsliceSingleHostExitsEarly(t *testing.T) {
	// RayCluster requesting 1 host with subslice annotation.
	// Since numOfHosts is 1, it should immediately exit early with Success and no warnings,
	// even if the targeted nodepool has zero nodes.
	rayCluster := getTestRayCluster("test-cluster", "tpu-group", "default", 1, 1, "4", "tpu-v4-podslice", "2x2x1", false)
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		tpuSubsliceTopologyAnnotation: "2x2x1",
	}
	rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector = map[string]string{
		gkeNodePoolLabel: "empty-tpu-pool",
	}

	// No nodes are provisioned (scaled to 0)
	nodeLister := setupNodeInformer()
	tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

	admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
	jsonRayCluster, _ := json.Marshal(rayCluster)
	admissionReview.Request.Object.Raw = jsonRayCluster
	admissionReview.Request.Object.Object = rayCluster

	resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
	assert.NoError(t, err)
	assert.True(t, resp.Allowed)
	assert.Equal(t, "Success", resp.Result.Status)
	assert.Len(t, resp.Warnings, 0, "Expected no warnings since single-host subslice skips node discovery")
}

func Test_validateRayCluster_DynamicSlicing_SkipsSubsliceAffinityCheck(t *testing.T) {
	tests := []struct {
		name                   string
		clusterAnnotations     map[string]string
		workerGroupAnnotations map[string]string
	}{
		{
			name: "worker group template annotation bypasses subslice affinity check",
			workerGroupAnnotations: map[string]string{
				tpuSubsliceTopologyAnnotation:                 "2x2x4",
				kueuev1beta2.PodSetRequiredTopologyAnnotation: gceTopologyBlockLabel,
			},
		},
		{
			name: "cluster annotation bypasses subslice affinity check",
			clusterAnnotations: map[string]string{
				skipTPUWebhookCheckAnnotation: "true",
			},
			workerGroupAnnotations: map[string]string{
				tpuSubsliceTopologyAnnotation: "2x2x4",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rayCluster := getTestRayCluster("test-cluster", "test-group", "test-namespace", 4, 1, "4", "tpu7x", "4x4x4", false)
			rayCluster.Labels = map[string]string{
				kueueconstants.QueueLabel: "user-queue",
			}
			rayCluster.Annotations = tc.clusterAnnotations
			rayCluster.Spec.WorkerGroupSpecs[0].Template.Annotations = tc.workerGroupAnnotations
			// Note: No parent topology in nodeSelector (dynamic slicing format)
			rayCluster.Spec.WorkerGroupSpecs[0].Template.Spec.NodeSelector = map[string]string{
				gkeTPUAcceleratorLabel: "tpu7x",
			}

			nodeLister := setupNodeInformer()
			tpuWebhookServer := NewTPUWebhookServer(nil, nodeLister)

			admissionReview := getTestAdmissionReview("RayCluster", "CREATE")
			jsonRayCluster, _ := json.Marshal(rayCluster)
			admissionReview.Request.Object.Raw = jsonRayCluster
			admissionReview.Request.Object.Object = rayCluster

			resp, err := tpuWebhookServer.validateRayCluster(admissionReview)
			assert.NoError(t, err)
			assert.True(t, resp.Allowed)
			assert.Equal(t, "Success", resp.Result.Status)
		})
	}
}

func Test_getSliceToTPUHosts(t *testing.T) {
	testCPUWorker := getTestCPUWorker("test-cluster", "test-group", "test-namespace")
	testTPUWorker := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x2", "4")
	expectedIds := make([]int, 64)
	for i := 0; i < 64; i++ {
		expectedIds[i] = i
	}

	tests := map[string]struct {
		numOfHosts              int32
		numReplicas             int
		podsInGroup             []*corev1.Pod
		expectedsliceToTPUHosts map[slice][]int
	}{
		"getSliceToTPUHosts with nil Pod list": {
			// this can occur when no Pods with the Ray group name have been cached
			// should return an empty mapping
			podsInGroup:             nil,
			expectedsliceToTPUHosts: make(map[slice][]int),
		},
		"getSliceToTPUHosts for with CPU pod list": {
			// sliceToTPUHosts should return an empty mapping
			numOfHosts:              int32(1),
			numReplicas:             4,
			podsInGroup:             getTestPods(testCPUWorker, "test-cluster", "test-namespace", 4),
			expectedsliceToTPUHosts: make(map[slice][]int),
		},
		"getSliceToTPUHosts for with TPU pod list": {
			// sliceToTPUHosts should be populated with TPU worker IDs
			numOfHosts:  int32(64),
			numReplicas: 2,
			podsInGroup: getTestInterceptedTPUPods(testTPUWorker, 128, 2, 64),
			expectedsliceToTPUHosts: map[slice][]int{
				slice{"test-cluster", "test-group", "test-namespace", 0, int32(64)}: expectedIds,
				slice{"test-cluster", "test-group", "test-namespace", 1, int32(64)}: expectedIds,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			podLister := setupInformer(tc.podsInGroup...)
			tpuWebhook := NewTPUWebhookServer(podLister, setupNodeInformer())
			sliceToTPUHosts, err := tpuWebhook.getSliceToTPUHosts("test-cluster", "test-group", "test-namespace", tc.numOfHosts)

			// sliceToTPUHosts should be populated with slices and unique TPU_WORKER_IDs for each Pod
			assert.Equal(t, err, nil)
			assert.Len(t, sliceToTPUHosts, len(tc.expectedsliceToTPUHosts))
			for slice, workerIDs := range sliceToTPUHosts {
				assert.Contains(t, tc.expectedsliceToTPUHosts, slice)
				assert.Equal(t, len(tc.expectedsliceToTPUHosts[slice]), len(workerIDs))
				sort.Ints(workerIDs)
				for index, value := range workerIDs {
					assert.Equal(t, tc.expectedsliceToTPUHosts[slice][index], value)
				}
			}
		})
	}
}

func Test_IsLastAdmittedPod(t *testing.T) {
	tests := map[string]struct {
		testPod        *corev1.Pod
		testWorkerID   string
		testReplicaID  string
		lastAdmitted   string
		isLastAdmitted bool
		expectedError  error
		useMutate      bool
	}{
		"isLastAdmittedPod Pod missing RayCluster label": {
			// missing Ray cluster label - returns error
			testPod:       getTestTPUWorker("", "test-group", "test-namespace", "tpu-v6e-slice", "4x4", "4"),
			testReplicaID: "test-group-0",
			expectedError: errors.New("Ray Pod created by KubeRay missing RayCluster label"),
		},
		"isLastAdmittedPod Pod does not request TPUs": {
			// pod is not a TPU pod, should return false
			testPod:        getTestCPUWorker("test-cluster", "test-group", "test-namespace"),
			isLastAdmitted: false,
		},
		"isLastAdmittedPod TPU Pod does not match lastAdmitted": {
			// TPU pod does not match lastAdmitted, return false
			testPod:        getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v6e-slice", "4x4", "4"),
			testWorkerID:   "4",
			testReplicaID:  "test-group-0",
			lastAdmitted:   "test-namespace-test-cluster-test-group-0-3",
			isLastAdmitted: false,
		},
		"isLastAdmittedPod TPU Pod matches lastAdmitted": {
			// TPU pod matches lastAdmitted, return true
			testPod:        getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v6e-slice", "4x4", "4"),
			isLastAdmitted: true,
			useMutate:      true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			testPod := tc.testPod.DeepCopy()

			// set up TPUWebhookServer
			testPodLister := setupInformer(testPod)
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

			if tc.useMutate {
				// Prepare admission review
				admissionReview := getTestAdmissionReview("Pod", "CREATE")
				jsonPod, _ := json.Marshal(testPod)
				admissionReview.Request.Object.Raw = jsonPod
				admissionReview.Request.Object.Object = testPod

				// Mutate the pod. This will set tpuWebhookServer.lastAdmitted.
				resp, err := tpuWebhookServer.mutatePod(admissionReview)
				assert.NoError(t, err)
				assert.NotNil(t, resp)

				// Apply patches to the pod so isLastAdmittedPod can find labels/env vars.
				patch, err := jsonpatch.DecodePatch(resp.Patch)
				assert.NoError(t, err)

				podBytes, _ := json.Marshal(testPod)
				modifiedPodBytes, err := patch.Apply(podBytes)
				assert.NoError(t, err)

				var modifiedPod corev1.Pod
				json.Unmarshal(modifiedPodBytes, &modifiedPod)
				testPod = &modifiedPod
			} else {
				// set TPU_WORKER_ID for testPod
				if containerRequestingTPUs(testPod.Spec.Containers...) {
					if tc.testReplicaID != "" {
						testPod.Labels[legacyReplicaIndexLabelKey] = tc.testReplicaID
						testPod.Spec.Containers[0].Env = []corev1.EnvVar{
							{
								Name:  "TPU_WORKER_ID",
								Value: tc.testWorkerID,
							},
						}
					}
				}
				if len(tc.lastAdmitted) > 0 {
					tpuWebhookServer.cacheCond.lastAdmitted = tc.lastAdmitted
				}
			}

			isLastAdmitted, err := tpuWebhookServer.isLastAdmittedPod(testPod)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.isLastAdmitted, isLastAdmitted)
			}
		})
	}
}

func Test_IsLastAdmittedPod_V7xMultiContainer(t *testing.T) {
	mk := func() *corev1.Pod {
		pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x", "2x2x2", "2")
		second := pod.Spec.Containers[0].DeepCopy()
		second.Name = "ray-worker-container-2"
		pod.Spec.Containers = append(pod.Spec.Containers, *second)
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		delete(pod.Labels, utils.RayWorkerReplicaIndexKey)
		delete(pod.Labels, utils.RayHostIndexKey)
		return pod
	}

	existing := mk()
	existing.Name = "existing-host-0"
	existing.Labels[legacyReplicaIndexLabelKey] = "test-group-0"
	existing.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "TPU_WORKER_ID", Value: "0"}}
	existing.Spec.Containers[1].Env = []corev1.EnvVar{{Name: "TPU_WORKER_ID", Value: "1"}}

	s := NewTPUWebhookServer(setupInformer(existing), setupNodeInformer())

	incoming := mk()
	review := getTestAdmissionReview("Pod", "CREATE")
	raw, _ := json.Marshal(incoming)
	review.Request.Object.Raw = raw
	review.Request.Object.Object = incoming

	resp, err := s.mutatePod(review)
	assert.NoError(t, err)
	patched := applyPatches(t, incoming, resp.Patch)

	id0, _, _ := getEnvironmentVariable("TPU_WORKER_ID", patched.Spec.Containers[0])
	id1, _, _ := getEnvironmentVariable("TPU_WORKER_ID", patched.Spec.Containers[1])
	assert.Equal(t, "2", id0)
	assert.Equal(t, "3", id1)
	assert.Equal(t, "test-group-0", patched.Labels[legacyReplicaIndexLabelKey])

	synced, err := s.isLastAdmittedPod(patched)
	assert.NoError(t, err)
	assert.True(t, synced)
	assert.True(t, s.cacheCond.synced)
}

func Test_MutatePod(t *testing.T) {
	tests := map[string]struct {
		testPod                      *corev1.Pod
		numOfHosts                   int
		existingPods                 int
		existingReplicas             int
		missingContainers            bool
		expectedWorkerID             string
		expectedReplicaID            int
		expectedWorkerName           string
		expectedHostnames            string
		expectedReplicaLabel         string
		expectedError                error
		expectedDevicePluginHostAddr map[string]interface{}
		expectedDevicePluginAddr     string
		checkMultiSlice              bool
		useKubeRayLabels             bool
	}{
		"mutatePod for CPU pod": {
			// no TPU requested - pass through.
			testPod:       getTestCPUWorker("test-cluster", "test-group", "test-namespace"),
			expectedError: nil,
		},
		"mutatePod missing cluster label": {
			// missing Ray cluster label - returns error
			testPod:       getTestTPUWorker("", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			expectedError: errors.New("Ray Pod created by KubeRay missing RayCluster label"),
		},
		"mutatePod missing container": {
			// missing containers - returns error
			testPod:           getTestCPUWorker("test-cluster", "test-group", "test-namespace"),
			missingContainers: true,
			expectedError:     errors.New("Container path not specified"),
		},
		"mutatePod missing gke-tpu-topology nodeSelector": {
			// requests TPUs, topology not specified - returns error
			testPod:           getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "", "4"),
			missingContainers: false,
			expectedError:     errors.New("Ray Pod created by KubeRay missing TPU topology nodeSelector"),
		},
		"mutatePod in single-host TPU worker group": {
			// requests TPUs, single-host - injects TPU_WORKER_ID, TPU_NAME and replicaIndex label
			testPod:                      getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			numOfHosts:                   1,
			existingPods:                 0,
			existingReplicas:             0,
			expectedWorkerID:             "0",
			expectedReplicaID:            0,
			expectedWorkerName:           fmt.Sprintf("%s-%d", "test-group", 0),
			expectedReplicaLabel:         fmt.Sprintf("%s-%d", "test-group", 0),
			expectedDevicePluginHostAddr: map[string]interface{}{"fieldRef": map[string]interface{}{"fieldPath": "status.hostIP"}},
			expectedDevicePluginAddr:     "$(TPU_DEVICE_PLUGIN_HOST_IP):2112",
		},
		"mutatePod first Pod in multi-host TPU worker group": {
			// requests TPUs, multi-host - injects hostname, subdomain, TPU_WORKER_ID, TPU_NAME,
			// TPU_HOSTNAMES, a podAffinity field, and the replicaIndex label
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x4", "4"),
			numOfHosts:         4,
			existingPods:       0,
			existingReplicas:   0,
			expectedWorkerID:   "0",
			expectedReplicaID:  0,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 0),
			expectedHostnames: strings.Join([]string{
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
			expectedReplicaLabel: fmt.Sprintf("%s-%d", "test-group", 0),
		},
		"mutatePod subsequent Pod in multi-host TPU worker group": {
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x4", "4"),
			numOfHosts:         4,
			existingPods:       3,
			existingReplicas:   1,
			expectedWorkerID:   "3",
			expectedReplicaID:  0,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 0),
			expectedHostnames: strings.Join([]string{
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
			expectedReplicaLabel: fmt.Sprintf("%s-%d", "test-group", 0),
		},
		"mutatePod first multi-host Pod in subsequent multi-slice TPU worker group": {
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x4", "4"),
			numOfHosts:         4,
			existingPods:       4,
			existingReplicas:   1,
			expectedWorkerID:   "0",
			expectedReplicaID:  1,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 1),
			expectedHostnames: strings.Join([]string{
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
			expectedReplicaLabel: fmt.Sprintf("%s-%d", "test-group", 1),
		},
		"mutatePod subsequent multi-host Pod in subsequent multi-slice TPU worker group": {
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x4", "4"),
			numOfHosts:         4,
			existingPods:       5,
			existingReplicas:   1,
			expectedWorkerID:   "1",
			expectedReplicaID:  1,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 1),
			expectedHostnames: strings.Join([]string{
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 1, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
			expectedReplicaLabel: fmt.Sprintf("%s-%d", "test-group", 1),
		},
		"mutatePod Multi-Slice TPU worker group": {
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x4", "4"),
			numOfHosts:         4,
			existingPods:       0,
			existingReplicas:   0,
			expectedWorkerID:   "0",
			expectedReplicaID:  0,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 0),
			expectedHostnames: strings.Join([]string{
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 0, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 1, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 2, "test-cluster", utils.HeadlessServiceSuffix),
				fmt.Sprintf("%s-%d-%d.%s-%s", "test-group", 0, 3, "test-cluster", utils.HeadlessServiceSuffix),
			}, ","),
			expectedReplicaLabel: fmt.Sprintf("%s-%d", "test-group", 0),
			checkMultiSlice:      true,
			useKubeRayLabels:     true,
		},
		"mutatePod single-host TPU worker group with KubeRay replica-index label only": {
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			numOfHosts:         1,
			existingPods:       0,
			existingReplicas:   0,
			expectedWorkerID:   "0",
			expectedReplicaID:  2,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 2),
			useKubeRayLabels:   true,
		},
		"mutatePod single-host Multi-Slice TPU worker group with KubeRay replica-index label only": {
			testPod:            getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x1", "4"),
			numOfHosts:         1,
			existingPods:       0,
			existingReplicas:   0,
			expectedWorkerID:   "0",
			expectedReplicaID:  1,
			expectedWorkerName: fmt.Sprintf("%s-%d", "test-group", 1),
			checkMultiSlice:    true,
			useKubeRayLabels:   true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			inputPod := tc.testPod.DeepCopy()

			if tc.missingContainers {
				inputPod.Spec.Containers = nil
			} else if tc.checkMultiSlice {
				// Inject MEGASCALE_NUM_SLICES so that the webhook injects dynamically
				// set multi-slice vars to Pods. MEGASCALE_NUM_SLICES is expected to be set
				// by the user or in the Ray application code.
				inputPod.Spec.Containers[0].Env = append(inputPod.Spec.Containers[0].Env, corev1.EnvVar{
					Name:  "MEGASCALE_NUM_SLICES",
					Value: "2",
				})
			}

			if tc.useKubeRayLabels {
				if inputPod.Labels == nil {
					inputPod.Labels = make(map[string]string)
				}
				inputPod.Labels[utils.RayWorkerReplicaIndexKey] = fmt.Sprint(tc.expectedReplicaID)
				if tc.numOfHosts > 1 {
					inputPod.Labels[utils.RayHostIndexKey] = tc.expectedWorkerID
				}
			}

			// set up admissionReview object
			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(inputPod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = inputPod

			// generate Pod list for the lister (simulating EXISTING pods, not the one being created)
			testTPUPods := getTestInterceptedTPUPods(inputPod, tc.existingPods, tc.existingReplicas, tc.numOfHosts)
			testPodLister := setupInformer(testTPUPods...)

			// set up TPUWebhookServer
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())
			admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)

			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
				return
			}

			if !containerRequestingTPUs(inputPod.Spec.Containers...) {
				assert.Empty(t, admissionResponse.Patch, "Expected no patches for non-TPU worker")
				return
			}

			var patches []patch
			json.Unmarshal(admissionResponse.Patch, &patches)

			// Helper: Find patch value by exact path
			findPatchValue := func(path string) interface{} {
				for _, p := range patches {
					if p["path"] == path {
						return p["value"]
					}
				}
				return nil
			}

			// Helper: Find Env Var map by name
			findEnvVarPatch := func(name string) map[string]interface{} {
				for _, p := range patches {
					if valList, ok := p["value"].([]interface{}); ok {
						for _, v := range valList {
							if vMap, ok := v.(map[string]interface{}); ok {
								if vMap["name"] == name {
									return vMap
								}
							}
						}
					}
					if valMap, ok := p["value"].(map[string]interface{}); ok {
						if valMap["name"] == name {
							return valMap
						}
					}
				}
				return nil
			}

			// Validate all expected patches exist.
			// 1. Check Replica Label
			if tc.useKubeRayLabels {
				assert.Nil(t, findPatchValue("/metadata/labels/replicaIndex"), "Legacy replicaIndex label should NOT be patched in Fast Path")
			} else {
				assert.Equal(t, tc.expectedReplicaLabel, findPatchValue("/metadata/labels/replicaIndex"))
			}

			// 2. Check TPU_WORKER_ID
			workerIDMap := findEnvVarPatch("TPU_WORKER_ID")
			if assert.NotNil(t, workerIDMap, "TPU_WORKER_ID patch missing") {
				assert.Equal(t, tc.expectedWorkerID, workerIDMap["value"])
			}

			// 3. Check TPU_NAME
			workerNameMap := findEnvVarPatch("TPU_NAME")
			if assert.NotNil(t, workerNameMap, "TPU_NAME patch missing") {
				assert.Equal(t, tc.expectedWorkerName, workerNameMap["value"])
			}

			// 4. Check Device Plugin Host IP
			pluginHostMap := findEnvVarPatch("TPU_DEVICE_PLUGIN_HOST_IP")
			assert.NotNil(t, pluginHostMap, "TPU_DEVICE_PLUGIN_HOST_IP missing")

			// 5. Check Device Plugin Addr
			pluginAddrMap := findEnvVarPatch("TPU_DEVICE_PLUGIN_ADDR")
			if assert.NotNil(t, pluginAddrMap, "TPU_DEVICE_PLUGIN_ADDR missing") {
				assert.Equal(t, "$(TPU_DEVICE_PLUGIN_HOST_IP):2112", pluginAddrMap["value"])
			}

			if tc.numOfHosts > 1 {
				// 6. Check Hostname
				assert.Equal(t, fmt.Sprintf("%s-%s", tc.expectedReplicaLabel, tc.expectedWorkerID), findPatchValue("/spec/hostname"))

				// 7. Check Subdomain
				assert.Equal(t, fmt.Sprintf("%s-%s", "test-cluster", utils.HeadlessServiceSuffix), findPatchValue("/spec/subdomain"))

				// 8. Check TPU_WORKER_HOSTNAMES
				hostnamesMap := findEnvVarPatch("TPU_WORKER_HOSTNAMES")
				if assert.NotNil(t, hostnamesMap, "TPU_WORKER_HOSTNAMES patch missing") {
					assert.Equal(t, tc.expectedHostnames, hostnamesMap["value"])
				}

				// 9. Check Affinity
				affinity := findPatchValue("/spec/affinity")
				assert.NotNil(t, affinity, "Affinity patch missing")
			}

			// 10. Check Multi-Slice / Megascale
			if tc.checkMultiSlice {
				sliceIDMap := findEnvVarPatch("MEGASCALE_SLICE_ID")
				if assert.NotNil(t, sliceIDMap, "MEGASCALE_SLICE_ID missing") {
					assert.Equal(t, fmt.Sprint(tc.expectedReplicaID), sliceIDMap["value"])
				}

				coordMap := findEnvVarPatch("MEGASCALE_COORDINATOR_ADDRESS")
				if assert.NotNil(t, coordMap, "MEGASCALE_COORDINATOR_ADDRESS missing") {
					assert.Equal(t, fmt.Sprintf("%s-0-0.%s-%s", "test-group", "test-cluster", utils.HeadlessServiceSuffix), coordMap["value"])
				}

				portMap := findEnvVarPatch("MEGASCALE_PORT")
				if assert.NotNil(t, portMap, "MEGASCALE_PORT missing") {
					assert.Equal(t, "8081", portMap["value"])
				}
			}
		})
	}
}

func Test_MutatePod_Subslice(t *testing.T) {
	tests := []struct {
		name              string
		nodeTopology      string
		subsliceTopology  string
		expectedHostnames string
		expectedTorchTopo string
		expectedAddresses string
	}{
		{
			name:              "multi-host subslice (2x4 in 4x4)",
			nodeTopology:      "4x4",
			subsliceTopology:  "2x4",
			expectedHostnames: "tpu-group-0-0.test-cluster-headless,tpu-group-0-1.test-cluster-headless",
			expectedTorchTopo: "2,4,1",
			expectedAddresses: "tpu-group-0-0.test-cluster-headless:8471,tpu-group-0-0.test-cluster-headless:8472,tpu-group-0-0.test-cluster-headless:8473,tpu-group-0-0.test-cluster-headless:8474,tpu-group-0-1.test-cluster-headless:8471,tpu-group-0-1.test-cluster-headless:8472,tpu-group-0-1.test-cluster-headless:8473,tpu-group-0-1.test-cluster-headless:8474",
		},
		{
			name:              "single-host subslice (2x2 in 2x4)",
			nodeTopology:      "2x4",
			subsliceTopology:  "2x2",
			expectedHostnames: "",
			expectedTorchTopo: "2,2,1",
			expectedAddresses: "localhost:8471,localhost:8472,localhost:8473,localhost:8474",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := getTestTPUWorker("test-cluster", "tpu-group", "default", "tpu-v6e-slice", tc.nodeTopology, "4")
			if pod.Annotations == nil {
				pod.Annotations = make(map[string]string)
			}
			pod.Annotations[tpuSubsliceTopologyAnnotation] = tc.subsliceTopology

			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(pod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = pod

			testPodLister := setupInformer()
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

			admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
			assert.NoError(t, err)
			assert.True(t, admissionResponse.Allowed)

			var patches []patch
			err = json.Unmarshal(admissionResponse.Patch, &patches)
			assert.NoError(t, err)

			findEnvVar := func(name string) (string, bool) {
				for _, p := range patches {
					if valMap, ok := p["value"].(map[string]interface{}); ok {
						if valMap["name"] == name {
							return valMap["value"].(string), true
						}
					} else if valSlice, ok := p["value"].([]interface{}); ok {
						for _, v := range valSlice {
							if valMap, ok := v.(map[string]interface{}); ok {
								if valMap["name"] == name {
									return valMap["value"].(string), true
								}
							}
						}
					}
				}
				return "", false
			}

			hostnames, foundHostnames := findEnvVar("TPU_WORKER_HOSTNAMES")
			if tc.expectedHostnames != "" {
				assert.True(t, foundHostnames, "TPU_WORKER_HOSTNAMES patch not found")
				assert.Equal(t, tc.expectedHostnames, hostnames)
			} else {
				assert.False(t, foundHostnames, "TPU_WORKER_HOSTNAMES should not be injected for single-host subslice")
			}

			torchTopo, foundTorchTopo := findEnvVar("TORCH_TPU_TOPOLOGY")
			assert.True(t, foundTorchTopo, "TORCH_TPU_TOPOLOGY patch not found")
			assert.Equal(t, tc.expectedTorchTopo, torchTopo)

			addresses, foundAddresses := findEnvVar("TORCH_TPU_SLICEBUILDER_ADDRESSES")
			assert.True(t, foundAddresses, "TORCH_TPU_SLICEBUILDER_ADDRESSES patch not found")
			assert.Equal(t, tc.expectedAddresses, addresses)
		})
	}
}

func Test_MutatePod_Subslice_Error(t *testing.T) {
	// Pod with 4x4 topology in nodeSelector, but 2x4 in subslice annotation.
	// 2x4 with 4 chips per host = 8 chips total / 4 chips per host = 2 hosts.
	pod := getTestTPUWorker("test-cluster", "tpu-group", "default", "tpu-v6e-slice", "4x4", "4")
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[tpuSubsliceTopologyAnnotation] = "2x4"

	// set up admissionReview object
	admissionReview := getTestAdmissionReview("Pod", "CREATE")
	jsonPod, _ := json.Marshal(pod)
	admissionReview.Request.Object.Raw = jsonPod
	admissionReview.Request.Object.Object = pod

	// Mock nodes: only 1 node, so requesting 2 hosts in subslice cannot match and will fail.
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
				Labels: map[string]string{
					gkeNodePoolLabel:         "tpu-pool",
					gceTopologyBlockLabel:    "block-1",
					gceTopologySubblockLabel: "subblock-1",
					gceTopologyHostLabel:     "host-1",
					gkeTPUAcceleratorLabel:   "tpu-v6e-slice",
					tpuTopologyLabel:         "4x4",
				},
			},
		},
	}

	testPodLister := setupInformer()
	nodeLister := setupNodeInformer(nodes...)
	tpuWebhookServer := NewTPUWebhookServer(testPodLister, nodeLister)

	// mutatePod should return an error since nodes exist but a subslice topologyKey could not be identified
	admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
	assert.Error(t, err)
	assert.Nil(t, admissionResponse)
	assert.Contains(t, err.Error(), "schedule pod for subslice on 1 possible nodes not possible")
}

func Test_mutatePod_DynamicSlicing_SkipsSubsliceAffinityInjection(t *testing.T) {
	tests := []struct {
		name            string
		annotations     map[string]string
		schedulingGates []corev1.PodSchedulingGate
	}{
		{
			name: "podset-required-topology annotation skips affinity injection",
			annotations: map[string]string{
				tpuSubsliceTopologyAnnotation:                 "2x2x4",
				kueuev1beta2.PodSetRequiredTopologyAnnotation: gceTopologyBlockLabel,
			},
		},
		{
			name: "podset-unconstrained-topology annotation skips affinity injection",
			annotations: map[string]string{
				tpuSubsliceTopologyAnnotation:                      "2x2x4",
				kueuev1beta2.PodSetUnconstrainedTopologyAnnotation: "true",
			},
		},
		{
			name: "TAS scheduling gate skips affinity injection",
			annotations: map[string]string{
				tpuSubsliceTopologyAnnotation: "2x2x4",
			},
			schedulingGates: []corev1.PodSchedulingGate{
				{Name: kueuev1beta2.TopologySchedulingGate},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x", "2x2x4", "4")
			pod.Labels[kueueconstants.QueueLabel] = "user-queue"
			pod.Annotations = tc.annotations
			pod.Spec.SchedulingGates = tc.schedulingGates

			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(pod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = pod

			nodes := []*corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-1",
						Labels: map[string]string{
							gkeNodePoolLabel:       "tpu-pool",
							gkeTPUAcceleratorLabel: "tpu7x",
						},
					},
				},
			}
			testPodLister := setupInformer()
			nodeLister := setupNodeInformer(nodes...)
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, nodeLister)

			admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
			assert.NoError(t, err)
			assert.NotNil(t, admissionResponse)
			assert.True(t, admissionResponse.Allowed)

			// Verify that no affinity patch is injected when Dynamic Slicing / Kueue TAS is used
			var patches []patch
			if len(admissionResponse.Patch) > 0 {
				err = json.Unmarshal(admissionResponse.Patch, &patches)
				assert.NoError(t, err)
				for _, p := range patches {
					assert.NotEqual(t, "/spec/affinity", p["path"], "Expected /spec/affinity patch to be skipped for Kueue TAS / Dynamic Slicing managed pod")
				}
			}
		})
	}
}

func Test_isDynamicSlicingOrKueueTASManaged(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		expected    bool
	}{
		{
			name:        "nil maps",
			annotations: nil,
			expected:    false,
		},
		{
			name:        "no annotations does not bypass",
			annotations: nil,
			expected:    false,
		},
		{
			name: "podset-required-topology annotation bypasses",
			annotations: map[string]string{
				kueuev1beta2.PodSetRequiredTopologyAnnotation: "cloud.google.com/gke-tpu-partition-2x2x2-id",
			},
			expected: true,
		},
		{
			name: "podset-slice-required-topology annotation bypasses",
			annotations: map[string]string{
				kueuev1beta2.PodSetSliceRequiredTopologyAnnotation: "cloud.google.com/gke-tpu-partition-4x4x4-id",
			},
			expected: true,
		},
		{
			name: "podset-slice-required-topology-constraints annotation bypasses",
			annotations: map[string]string{
				kueuev1beta2.PodSetSliceRequiredTopologyConstraintsAnnotation: `[{"topologyLevel":"cloud.google.com/gke-tpu-partition-4x4x4-id","sliceSize":16}]`,
			},
			expected: true,
		},
		{
			name: "podset-preferred-topology annotation bypasses",
			annotations: map[string]string{
				kueuev1beta2.PodSetPreferredTopologyAnnotation: "cloud.google.com/gce-topology-block",
			},
			expected: true,
		},
		{
			name: "podset-unconstrained-topology=true annotation bypasses",
			annotations: map[string]string{
				kueuev1beta2.PodSetUnconstrainedTopologyAnnotation: "true",
			},
			expected: true,
		},
		{
			name: "podset-unconstrained-topology=false annotation does not bypass",
			annotations: map[string]string{
				kueuev1beta2.PodSetUnconstrainedTopologyAnnotation: "false",
			},
			expected: false,
		},
		{
			name: "skip-tpu-webhook-check=true bypasses",
			annotations: map[string]string{
				skipTPUWebhookCheckAnnotation: "true",
			},
			expected: true,
		},
		{
			name: "skip-tpu-webhook-check=false does not bypass",
			annotations: map[string]string{
				skipTPUWebhookCheckAnnotation: "false",
			},
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			actual := isDynamicSlicingOrKueueTASManaged(tc.annotations)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func Test_mutatePod_NonTAS_Kueue_InjectsAffinity(t *testing.T) {
	pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x", "4x4x4", "4")
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Labels[kueueconstants.QueueLabel] = "user-queue"
	// No TAS annotations on the pod

	admissionReview := getTestAdmissionReview("Pod", "CREATE")
	jsonPod, _ := json.Marshal(pod)
	admissionReview.Request.Object.Raw = jsonPod
	admissionReview.Request.Object.Object = pod

	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
				Labels: map[string]string{
					gkeNodePoolLabel:       "tpu-pool",
					gkeTPUAcceleratorLabel: "tpu7x",
				},
			},
		},
	}
	testPodLister := setupInformer()
	nodeLister := setupNodeInformer(nodes...)
	tpuWebhookServer := NewTPUWebhookServer(testPodLister, nodeLister)

	admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
	assert.NoError(t, err)
	assert.NotNil(t, admissionResponse)
	assert.True(t, admissionResponse.Allowed)

	// Verify that affinity patch IS injected for non-TAS Kueue pods
	var patches []patch
	err = json.Unmarshal(admissionResponse.Patch, &patches)
	assert.NoError(t, err)
	var foundAffinity bool
	for _, p := range patches {
		if p["path"] == "/spec/affinity" {
			foundAffinity = true
		}
	}
	assert.True(t, foundAffinity, "Expected /spec/affinity patch to be injected for non-TAS Kueue pod")
}

func Test_GenerateHeadlessServiceName(t *testing.T) {
	tests := map[string]struct {
		testRayClusterName  string
		expectedServiceName string
	}{
		"RayCluster name + -{HEADLESS_SERVICE_SUFFIX} is less than 50 chars, no truncation": {
			testRayClusterName:  "test-raycluster", // 15 chars
			expectedServiceName: utils.CheckName(fmt.Sprintf("%s-%s", "test-raycluster", utils.HeadlessServiceSuffix)),
		},
		"RayCluster name + -{HEADLESS_SERVICE_SUFFIX} is more than 50 chars, name is truncated": {
			testRayClusterName:  "extremely-really-really-long-test-raycluster-name", // 49 chars
			expectedServiceName: utils.CheckName(fmt.Sprintf("%s-%s", "extremely-really-really-long-test-raycluster-name", utils.HeadlessServiceSuffix)),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			serviceName := generateHeadlessServiceName(tc.testRayClusterName)
			assert.Equal(t, tc.expectedServiceName, serviceName)
		})
	}
}

// getCertFromServer is helper function to fetch the certificate currently being served.
func getCertFromServer(t *testing.T, addr string) *x509.Certificate {
	t.Helper()

	// Create a TLS config for self-signed certificate.
	conf := &tls.Config{InsecureSkipVerify: true}

	conn, err := tls.Dial("tcp", addr, conf)
	if err != nil {
		t.Fatalf("Failed to dial TLS server at %s: %v", addr, err)
	}
	defer conn.Close()

	// Get the certificate chain.
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		t.Fatal("Server did not present any certificates.")
	}
	return certs[0]
}

// generateTestCertKeyPair is a helper function to create a new self-signed cert/key pair for testing.
func generateTestCertKeyPair(t *testing.T, orgName, certPath, keyPath string) {
	t.Helper()

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("Failed to generate private key: %v", err)
	}

	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("Failed to generate serial number: %v", err)
	}

	// Define the Certificate for test.
	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject:      pkix.Name{Organization: []string{orgName}},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(5 * time.Minute),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("Failed to create certificate: %v", err)
	}

	// Write certificate file.
	certOut, _ := os.Create(certPath)
	defer certOut.Close()
	pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	// Write key file.
	keyOut, _ := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	defer keyOut.Close()
	privBytes, _ := x509.MarshalPKCS8PrivateKey(priv)
	pem.Encode(keyOut, &pem.Block{Type: "PRIVATE KEY", Bytes: privBytes})
}

// TestWebhookCertReloadsOnChange verifies that the server correctly reloads TLS certificate.
func TestWebhookCertReloadsOnChange(t *testing.T) {
	tmpDir := t.TempDir()

	origCertFile, origKeyFile, origBindAddr := CertFile, KeyFile, BindAddr
	t.Cleanup(func() {
		CertFile = origCertFile
		KeyFile = origKeyFile
		BindAddr = origBindAddr
	})

	// Set webhook flags.
	CertFile = filepath.Join(tmpDir, "tls.crt")
	KeyFile = filepath.Join(tmpDir, "tls.key")
	BindAddr = "127.0.0.1:45443" // arbitrary unique port

	// Generate the initial certificate and key.
	generateTestCertKeyPair(t, "Test-Cert", CertFile, KeyFile)

	// Start the webhook server.
	go func() {
		err := startServer(NewTPUWebhookServer(nil, setupNodeInformer()))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Logf("Webhook server failed unexpectedly: %v", err)
		}
	}()
	time.Sleep(500 * time.Millisecond)

	// Verify initial certificate.
	initialCert := getCertFromServer(t, BindAddr)
	assert.Equal(t, "Test-Cert", initialCert.Subject.Organization[0], "Unexpected initial certificate")
	t.Logf("Successfully connected and verified initial certificate.")

	// Update certificate file.
	t.Log("Generating and writing reloaded certificate...")
	generateTestCertKeyPair(t, "Reloaded-Cert", CertFile, KeyFile)
	time.Sleep(500 * time.Millisecond) // Give cert-watcher time to reload.

	// Check for the new certificate.
	reloadedCert := getCertFromServer(t, BindAddr)
	assert.Equal(t, "Reloaded-Cert", reloadedCert.Subject.Organization[0], "Expected reloaded cert with new org")

	// Final check to ensure the new cert is different from the old one.
	assert.NotEqual(t, initialCert.SerialNumber, reloadedCert.SerialNumber, "Certificate was not reloaded; serial number is unchanged.")
	t.Logf("Server successfully reloaded the certificate with cert-watcher.")
}

func Test_GetTPUProcessAddresses(t *testing.T) {
	tests := map[string]struct {
		numOfHosts       int32
		numTpuContainers int
		clusterName      string
		replicaIndex     int
		expected         string
		expectedError    error
	}{
		"getTPUProcessAddresses with NumOfHosts == 0": {
			// Invalid case - NumOfHosts can't be 0.
			numOfHosts:       0,
			numTpuContainers: 2,
			clusterName:      "test-cluster",
			replicaIndex:     0,
			expectedError:    errors.New("workerGroupSpec NumOfHosts not set"),
		},
		"getTPUProcessAddresses single host, multi-container": {
			// 1 host, 2 containers -> generates 2 ports on host 0.
			numOfHosts:       1,
			numTpuContainers: 2,
			clusterName:      "test-cluster",
			replicaIndex:     0,
			expected: strings.Join([]string{
				fmt.Sprintf("test-group-0-0.test-cluster-%s:8471", utils.HeadlessServiceSuffix),
				fmt.Sprintf("test-group-0-0.test-cluster-%s:8472", utils.HeadlessServiceSuffix),
			}, ","),
		},
		"getTPUProcessAddresses multi-host, multi-container.": {
			// 2 hosts, 2 containers -> generates 4 addresses.
			numOfHosts:       2,
			numTpuContainers: 2,
			clusterName:      "test-cluster",
			replicaIndex:     1,
			expected: strings.Join([]string{
				fmt.Sprintf("test-group-1-0.test-cluster-%s:8471", utils.HeadlessServiceSuffix),
				fmt.Sprintf("test-group-1-0.test-cluster-%s:8472", utils.HeadlessServiceSuffix),
				fmt.Sprintf("test-group-1-1.test-cluster-%s:8471", utils.HeadlessServiceSuffix),
				fmt.Sprintf("test-group-1-1.test-cluster-%s:8472", utils.HeadlessServiceSuffix),
			}, ","),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			actual, err := getTPUProcessAddresses(tc.numOfHosts, tc.numTpuContainers, "test-group", tc.clusterName, tc.replicaIndex)

			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, actual)
			}
		})
	}
}

func Test_MutatePod_V7x(t *testing.T) {
	tests := map[string]struct {
		numOfHosts              int32
		customEnv               []corev1.EnvVar
		expectedWorkerID        string
		expectedPort            string
		expectedLogDir          string
		expectedMegascalePort   string
		expectedMegascaleCoord  string
		expectPatchForAddresses bool
		expectPatchForPort      bool
		isMultiSlice            bool
	}{
		"v7x standard multi-container injection": {
			numOfHosts:              2,
			customEnv:               nil,
			expectedWorkerID:        "1",
			expectedPort:            "8472", // Base port + 1
			expectedLogDir:          "/tmp/tpu-logs/ray-worker-2",
			expectPatchForAddresses: true,
			expectPatchForPort:      true,
			isMultiSlice:            false,
		},
		"v7x respects user-defined ports and addresses": {
			numOfHosts: 2,
			customEnv: []corev1.EnvVar{
				{Name: "TPU_PROCESS_PORT", Value: "9999"},
				{Name: "TPU_PROCESS_ADDRESSES", Value: "custom-mesh:9999"},
			},
			expectedWorkerID:        "1",
			expectedLogDir:          "/tmp/tpu-logs/ray-worker-2",
			expectPatchForAddresses: false,
			expectPatchForPort:      false,
			isMultiSlice:            false,
		},
		"v7x megascale multi-slice coordination": {
			numOfHosts: 2,
			customEnv: []corev1.EnvVar{
				{Name: "MEGASCALE_NUM_SLICES", Value: "2"},
			},
			expectedWorkerID:        "1",
			expectedPort:            "8472",
			expectedLogDir:          "/tmp/tpu-logs/ray-worker-2",
			expectedMegascalePort:   "8082", // Base port + 1
			expectedMegascaleCoord:  fmt.Sprintf("test-group-0-0.test-cluster-%s:8081", utils.HeadlessServiceSuffix),
			expectPatchForAddresses: true,
			expectPatchForPort:      true,
			isMultiSlice:            true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			inputPod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x-standard-4t", "2x2x2", "2")

			// Add user-specified env vars
			if tc.customEnv != nil {
				inputPod.Spec.Containers[0].Env = append(inputPod.Spec.Containers[0].Env, tc.customEnv...)
			}

			// Add a second container that requests TPU.
			secondContainer := inputPod.Spec.Containers[0].DeepCopy()
			secondContainer.Name = "ray-worker-2"
			inputPod.Spec.Containers = append(inputPod.Spec.Containers, *secondContainer)

			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(inputPod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = inputPod

			testPodLister := setupInformer()
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

			// Validate Pod mutation for a Ironwood (v7x) TPU Pod contains the expected patches.
			admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
			assert.NoError(t, err)

			var patches []patch
			json.Unmarshal(admissionResponse.Patch, &patches)

			// Helper to find Env Var patches per container
			findContainerEnvPatch := func(name string) map[string]interface{} {
				for _, p := range patches {
					if p["path"] == "/spec/containers/1/env" || p["path"] == "/spec/containers/1/env/-" {
						if valList, ok := p["value"].([]interface{}); ok {
							for _, v := range valList {
								if vMap, ok := v.(map[string]interface{}); ok {
									if vMap["name"] == name {
										return vMap
									}
								}
							}
						}
						if valMap, ok := p["value"].(map[string]interface{}); ok {
							if valMap["name"] == name {
								return valMap
							}
						}
					}
				}
				return nil
			}

			// Check TPU_WORKER_ID, should be unique per container in the slice.
			workerIDMap := findContainerEnvPatch("TPU_WORKER_ID")
			assert.NotNil(t, workerIDMap, "TPU_WORKER_ID patch missing")
			assert.Equal(t, tc.expectedWorkerID, workerIDMap["value"])

			// Check TPU_NAME, this is a unique ID for the TPU slice.
			tpuNameMap := findContainerEnvPatch("TPU_NAME")
			assert.NotNil(t, tpuNameMap, "TPU_NAME patch missing")
			assert.Equal(t, "test-group-0", tpuNameMap["value"])

			// Check networking related fields and env vars
			addressMap := findContainerEnvPatch("TPU_PROCESS_ADDRESSES")
			if tc.expectPatchForAddresses {
				assert.NotNil(t, addressMap, "Expected TPU_PROCESS_ADDRESSES patch")
				assert.Contains(t, addressMap["value"].(string), "test-group-0-0")
			} else {
				assert.Nil(t, addressMap, "Webhook overwrote user-defined TPU_PROCESS_ADDRESSES")
			}

			portMap := findContainerEnvPatch("TPU_PROCESS_PORT")
			if tc.expectPatchForPort {
				assert.NotNil(t, portMap, "Expected TPU_PROCESS_PORT patch")
				assert.Equal(t, tc.expectedPort, portMap["value"])
			} else {
				assert.Nil(t, portMap, "Webhook overwrote user-defined TPU_PROCESS_PORT")
			}

			// Validate Megascale / multi-slice logic
			if tc.isMultiSlice {
				megascalePortMap := findContainerEnvPatch("MEGASCALE_PORT")
				assert.NotNil(t, megascalePortMap, "MEGASCALE_PORT patch missing")
				assert.Equal(t, tc.expectedMegascalePort, megascalePortMap["value"])

				coordMap := findContainerEnvPatch("MEGASCALE_COORDINATOR_ADDRESS")
				assert.NotNil(t, coordMap, "MEGASCALE_COORDINATOR_ADDRESS patch missing")
				assert.Equal(t, tc.expectedMegascaleCoord, coordMap["value"])
			}
		})
	}
}

// TestLegacyMutateGracefulDegradation verifies that two mutate requests can
// concurrently complete without a cache sync, falling back to a timeout.
func TestLegacyMutateGracefulDegradation(t *testing.T) {
	// Running under synctest allows the timeout to occur instantly.
	synctest.Test(t, func(t *testing.T) {
		// Setup fake clientset and informer
		fakeClient := fake.NewSimpleClientset()
		// Use a non-zero resync period to avoid hitting non-bubbled global channels in client-go
		factory := informers.NewSharedInformerFactory(fakeClient, 12*time.Hour)
		podLister := factory.Core().V1().Pods().Lister()

		stopCh := make(chan struct{})
		defer close(stopCh)
		factory.Start(stopCh)
		synctest.Wait()

		// Set up server with no informer callback.
		tpuWebhookServer := NewTPUWebhookServer(podLister, setupNodeInformer())

		var wg sync.WaitGroup
		for id := range 2 {
			pod := getTestTPUWorker("my-cluster", "my-group", "default", "tpu-v4-podslice", "2x2x2", "4")
			pod.Name = fmt.Sprintf("pod-%d", id)

			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(pod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object = runtime.RawExtension{Object: pod}
			admissionReview.Request.Namespace = "default"

			body, _ := json.Marshal(admissionReview)
			req := httptest.NewRequest("POST", "/mutate", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			wg.Go(func() { tpuWebhookServer.Mutate(w, req) })
		}

		wg.Wait()
	})
}

func TestMutatePodLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Parameters for the load test
		numCreations := 50
		numDeletions := 20
		clusterName := "load-test-cluster"
		groupName := "tpu-group"
		namespace := "default"

		// Setup fake clientset and informer
		fakeClient := fake.NewSimpleClientset()
		// Use a non-zero resync period to avoid hitting non-bubbled global channels in client-go
		factory := informers.NewSharedInformerFactory(fakeClient, 12*time.Hour)
		podInformer := factory.Core().V1().Pods().Informer()
		podLister := factory.Core().V1().Pods().Lister()

		stopCh := make(chan struct{})
		defer close(stopCh)
		factory.Start(stopCh)
		synctest.Wait()

		tpuWebhookServer := NewTPUWebhookServer(podLister, setupNodeInformer())
		podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: tpuWebhookServer.addPod,
		})

		var wg sync.WaitGroup
		var mu sync.Mutex
		createdPods := make(map[string]*corev1.Pod)

		// Channel to track pods ready for deletion
		toDelete := make(chan string, numCreations)

		// 1. Goroutine for concurrent creations
		wg.Add(numCreations)
		for i := 0; i < numCreations; i++ {
			go func(id int) {
				defer wg.Done()

				pod := getTestTPUWorker(clusterName, groupName, namespace, "tpu-v4-podslice", "2x2x2", "4")
				pod.Name = fmt.Sprintf("pod-%d", id)

				admissionReview := getTestAdmissionReview("Pod", "CREATE")
				jsonPod, _ := json.Marshal(pod)
				admissionReview.Request.Object.Raw = jsonPod
				admissionReview.Request.Object = runtime.RawExtension{Object: pod}
				admissionReview.Request.Namespace = namespace

				body, _ := json.Marshal(admissionReview)
				req := httptest.NewRequest("POST", "/mutate", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()

				tpuWebhookServer.Mutate(w, req)

				if w.Code != http.StatusOK {
					t.Errorf("Mutation failed for pod %d: %s", id, w.Body.String())
					return
				}

				var resp admissionv1.AdmissionReview
				json.Unmarshal(w.Body.Bytes(), &resp)

				// Apply patches to the pod
				patchedPod := applyPatches(t, pod, resp.Response.Patch)

				// Persist to fake client (triggers informer AddFunc)
				_, err := fakeClient.CoreV1().Pods(namespace).Create(context.TODO(), patchedPod, metav1.CreateOptions{})
				if err != nil {
					t.Errorf("Failed to create pod in fake client: %v", err)
					return
				}

				mu.Lock()
				createdPods[patchedPod.Name] = patchedPod
				mu.Unlock()

				toDelete <- patchedPod.Name
			}(i)
		}

		// 2. Goroutine for concurrent deletions
		var delWg sync.WaitGroup
		delWg.Add(numDeletions)
		go func() {
			for i := 0; i < numDeletions; i++ {
				podName := <-toDelete
				go func(name string) {
					defer delWg.Done()
					// Simulate some delay
					time.Sleep(10 * time.Millisecond)
					err := fakeClient.CoreV1().Pods(namespace).Delete(context.TODO(), name, metav1.DeleteOptions{})
					if err != nil {
						t.Errorf("Failed to delete pod %s: %v", name, err)
					}
					mu.Lock()
					delete(createdPods, name)
					mu.Unlock()
				}(podName)
			}
		}()

		wg.Wait()
		delWg.Wait()

		// Wait for informer to catch up
		synctest.Wait()

		// Final verification
		finalPods, _ := fakeClient.CoreV1().Pods(namespace).List(context.TODO(), metav1.ListOptions{})
		expectedCount := numCreations - numDeletions
		assert.Equal(t, expectedCount, len(finalPods.Items), "Final pod count mismatch")

		workerIDs := make(map[string]bool)
		for _, p := range finalPods.Items {
			replicaIndex := p.Labels[legacyReplicaIndexLabelKey]
			// Find TPU_WORKER_ID in env
			var workerID string
			for _, c := range p.Spec.Containers {
				for _, env := range c.Env {
					if env.Name == "TPU_WORKER_ID" {
						workerID = env.Value
						break
					}
				}
			}

			key := fmt.Sprintf("%s-%s", replicaIndex, workerID)
			if workerIDs[key] {
				t.Errorf("Duplicate (replicaIndex, TPU_WORKER_ID) found: %s", key)
			}
			workerIDs[key] = true
			klog.Infof("Pod %s: %s", p.Name, key)
		}
	})
}

// applyPatches applies JSON patches to a Pod object using RFC 6902 json-patch.
func applyPatches(t *testing.T, pod *corev1.Pod, patchBytes []byte) *corev1.Pod {
	if len(patchBytes) == 0 {
		return pod
	}
	podJSON, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("Failed to marshal pod: %v", err)
	}
	patch, err := jsonpatch.DecodePatch(patchBytes)
	if err != nil {
		t.Fatalf("Failed to decode patch: %v", err)
	}
	patchedJSON, err := patch.Apply(podJSON)
	if err != nil {
		t.Fatalf("Failed to apply patch: %v", err)
	}
	var patchedPod corev1.Pod
	err = json.Unmarshal(patchedJSON, &patchedPod)
	if err != nil {
		t.Fatalf("Failed to unmarshal patched pod: %v", err)
	}
	return &patchedPod
}

func TestSliceIsSubset(t *testing.T) {
	table := []struct {
		name   string
		parent string
		child  string
		want   bool
	}{
		{
			name:   "equal slices",
			parent: "2x2x4",
			child:  "2x2x4",
			want:   true,
		},
		{
			name:   "smaller subset",
			parent: "2x2x4",
			child:  "2x2x2",
			want:   true,
		},
		{
			name:   "larger child dimension",
			parent: "2x2x4",
			child:  "2x2x8",
			want:   false,
		},
		{
			name:   "different dimension count",
			parent: "2x2",
			child:  "2x2x2",
			want:   false,
		},
		{
			name:   "string comparison bug check - subslice larger",
			parent: "4x4",
			child:  "2x16",
			want:   false,
		},
		{
			name:   "string comparison bug check - subslice smaller",
			parent: "1x10",
			child:  "1x2",
			want:   true,
		},
	}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {
			got := sliceIsSubset(tc.parent, tc.child)
			assert.Equal(t, tc.want, got)
		})
	}
}

func Test_ReplaceEnvVarPatch(t *testing.T) {
	patches := []patch{}
	envVar := corev1.EnvVar{Name: "FOO", Value: "bar"}
	patches = replaceEnvVarPatch(patches, envVar, "/spec/containers/0/env", 2)
	assert.Len(t, patches, 1)
	assert.Equal(t, "replace", patches[0]["op"])
	assert.Equal(t, "/spec/containers/0/env/2", patches[0]["path"])
	assert.Equal(t, envVar, patches[0]["value"])
}

func Test_SetEnvVarPatch(t *testing.T) {
	envVar := corev1.EnvVar{Name: "FOO", Value: "bar"}

	t.Run("replace existing index", func(t *testing.T) {
		patches, exists := setEnvVarPatch([]patch{}, envVar, "/spec/containers/0/env", 3, true)
		assert.True(t, exists)
		assert.Len(t, patches, 1)
		assert.Equal(t, "replace", patches[0]["op"])
		assert.Equal(t, "/spec/containers/0/env/3", patches[0]["path"])
		assert.Equal(t, envVar, patches[0]["value"])
	})

	t.Run("add to existing array", func(t *testing.T) {
		patches, exists := setEnvVarPatch([]patch{}, envVar, "/spec/containers/0/env", -1, true)
		assert.True(t, exists)
		assert.Len(t, patches, 1)
		assert.Equal(t, "add", patches[0]["op"])
		assert.Equal(t, "/spec/containers/0/env/-", patches[0]["path"])
		assert.Equal(t, envVar, patches[0]["value"])
	})

	t.Run("add to uninitialized array", func(t *testing.T) {
		patches, exists := setEnvVarPatch([]patch{}, envVar, "/spec/containers/0/env", -1, false)
		assert.True(t, exists)
		assert.Len(t, patches, 1)
		assert.Equal(t, "add", patches[0]["op"])
		assert.Equal(t, "/spec/containers/0/env", patches[0]["path"])
		assert.Equal(t, []corev1.EnvVar{envVar}, patches[0]["value"])
	})
}

func Test_InjectHostnames_ReplaceExisting(t *testing.T) {
	container := corev1.Container{
		Env: []corev1.EnvVar{
			{Name: "OTHER", Value: "val"},
			{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
		},
	}
	var patches []patch
	exists := injectHostnames("test-cluster", "host-0,host-1", "/spec/containers/0/env", container, &patches, true)
	assert.True(t, exists)
	assert.Len(t, patches, 1)
	assert.Equal(t, "replace", patches[0]["op"])
	assert.Equal(t, "/spec/containers/0/env/1", patches[0]["path"])
	assert.Equal(t, corev1.EnvVar{Name: "TPU_WORKER_HOSTNAMES", Value: "host-0,host-1"}, patches[0]["value"])
}

func Test_MutatePod_TPU7x_WardenMutatingPrePopulatedDefaults_NoDuplicateEnvVars(t *testing.T) {
	// Simulate GKE 1.37+ admission order where warden-mutating runs before kuberay-tpu-webhook
	// and pre-populates default single-host env vars on a multi-host tpu7x Pod (worker ID 1).
	pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x", "2x2x2", "4")
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[utils.RayWorkerReplicaIndexKey] = "0"
	pod.Labels[utils.RayHostIndexKey] = "1"

	// Pre-populate container.Env with warden-mutating defaults and existing app env vars.
	pod.Spec.Containers[0].Env = []corev1.EnvVar{
		{Name: "APP_ENV_A", Value: "alpha"},
		{Name: "TPU_WORKER_ID", Value: "0"},
		{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
		{Name: "TPU_PROCESS_ADDRESSES", Value: "localhost:8471"},
		{Name: "APP_ENV_B", Value: "beta"},
	}

	admissionReview := getTestAdmissionReview("Pod", "CREATE")
	jsonPod, _ := json.Marshal(pod)
	admissionReview.Request.Object.Raw = jsonPod
	admissionReview.Request.Object.Object = pod

	testPodLister := setupInformer()
	tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

	admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
	assert.NoError(t, err)
	assert.NotNil(t, admissionResponse)
	assert.True(t, admissionResponse.Allowed)

	var patches []patch
	err = json.Unmarshal(admissionResponse.Patch, &patches)
	assert.NoError(t, err)

	// Check each patch on container 0:
	// TPU_WORKER_ID should be a "replace" patch at /spec/containers/0/env/1
	// TPU_WORKER_HOSTNAMES should be a "replace" patch at /spec/containers/0/env/2
	// TPU_PROCESS_ADDRESSES should be a "replace" patch at /spec/containers/0/env/3
	// NONE of them should be appended to /spec/containers/0/env/-
	foundWorkerIDReplace := false
	foundHostnamesReplace := false
	foundAddressesReplace := false

	for _, p := range patches {
		path := p["path"].(string)
		op := p["op"].(string)

		if valMap, ok := p["value"].(map[string]interface{}); ok {
			name := valMap["name"]
			if name == "TPU_WORKER_ID" {
				if op == "replace" && path == "/spec/containers/0/env/1" {
					foundWorkerIDReplace = true
					assert.Equal(t, "1", valMap["value"])
				}
				assert.NotEqual(t, "/spec/containers/0/env/-", path, "TPU_WORKER_ID should NOT be appended to /env/-")
			}
			if name == "TPU_WORKER_HOSTNAMES" {
				if op == "replace" && path == "/spec/containers/0/env/2" {
					foundHostnamesReplace = true
					assert.NotEqual(t, "localhost", valMap["value"])
				}
				assert.NotEqual(t, "/spec/containers/0/env/-", path, "TPU_WORKER_HOSTNAMES should NOT be appended to /env/-")
			}
			if name == "TPU_PROCESS_ADDRESSES" {
				if op == "replace" && path == "/spec/containers/0/env/3" {
					foundAddressesReplace = true
					assert.NotEqual(t, "localhost:8471", valMap["value"])
				}
				assert.NotEqual(t, "/spec/containers/0/env/-", path, "TPU_PROCESS_ADDRESSES should NOT be appended to /env/-")
			}
		}
	}

	assert.True(t, foundWorkerIDReplace, "Expected TPU_WORKER_ID replace patch at /spec/containers/0/env/1")
	assert.True(t, foundHostnamesReplace, "Expected TPU_WORKER_HOSTNAMES replace patch at /spec/containers/0/env/2")
	assert.True(t, foundAddressesReplace, "Expected TPU_PROCESS_ADDRESSES replace patch at /spec/containers/0/env/3")

	// Apply patches and verify that no duplicate env vars exist in the resulting container.Env
	patchedPod := applyPatches(t, pod, admissionResponse.Patch)
	envVarCounts := make(map[string]int)
	for _, envVar := range patchedPod.Spec.Containers[0].Env {
		envVarCounts[envVar.Name]++
	}

	for envName, count := range envVarCounts {
		assert.Equal(t, 1, count, "EnvVar %s appears %d times in container.Env, expected exactly 1", envName, count)
	}

	// Verify the values
	for _, envVar := range patchedPod.Spec.Containers[0].Env {
		switch envVar.Name {
		case "TPU_WORKER_ID":
			assert.Equal(t, "1", envVar.Value)
		case "TPU_WORKER_HOSTNAMES":
			assert.Contains(t, envVar.Value, "test-group-0-0")
			assert.NotEqual(t, "localhost", envVar.Value)
		case "TPU_PROCESS_ADDRESSES":
			assert.Contains(t, envVar.Value, "test-group-0-0.")
			assert.Contains(t, envVar.Value, ":8471")
			assert.NotEqual(t, "localhost:8471", envVar.Value)
		case "APP_ENV_A":
			assert.Equal(t, "alpha", envVar.Value)
		case "APP_ENV_B":
			assert.Equal(t, "beta", envVar.Value)
		}
	}
}

func Test_MutatePod_TPU7x_MultiContainer_WardenMutatingPrePopulatedDefaults_NoDuplicateEnvVars(t *testing.T) {
	testCases := []struct {
		name                   string
		topology               string
		replicaIndex           string
		hostIndex              string
		container1InitWorkerID string
		expectedWorkerID0      string
		expectedWorkerID1      string
	}{
		{
			name:                   "multi-host host 1 with container 1 pre-populated with container index",
			topology:               "2x2x2",
			replicaIndex:           "0",
			hostIndex:              "1",
			container1InitWorkerID: "1",
			expectedWorkerID0:      "2",
			expectedWorkerID1:      "3",
		},
		{
			name:                   "multi-host host 1 with TPU_WORKER_ID=0 in every TPU container",
			topology:               "2x2x2",
			replicaIndex:           "0",
			hostIndex:              "1",
			container1InitWorkerID: "0",
			expectedWorkerID0:      "2",
			expectedWorkerID1:      "3",
		},
		{
			name:                   "multi-host host 0 with TPU_WORKER_ID=0 in every TPU container",
			topology:               "2x2x2",
			replicaIndex:           "0",
			hostIndex:              "0",
			container1InitWorkerID: "0",
			expectedWorkerID0:      "0",
			expectedWorkerID1:      "1",
		},
		{
			name:                   "single-host with replica-index label only and TPU_WORKER_ID=0 in every TPU container",
			topology:               "2x2x1",
			replicaIndex:           "2",
			hostIndex:              "",
			container1InitWorkerID: "0",
			expectedWorkerID0:      "0",
			expectedWorkerID1:      "1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// If warden-mutating runs first on a multi-container Ironwood TPU pod (2 TPU containers),
			// verify both containers receive unique worker IDs (hostIndex*2 + containerIndex) via in-place replacement.
			pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x", tc.topology, "2")
			if pod.Labels == nil {
				pod.Labels = make(map[string]string)
			}
			pod.Labels[utils.RayWorkerReplicaIndexKey] = tc.replicaIndex
			if tc.hostIndex != "" {
				pod.Labels[utils.RayHostIndexKey] = tc.hostIndex
			}

			pod.Spec.Containers[0].Env = []corev1.EnvVar{
				{Name: "APP_ENV", Value: "worker-1"},
				{Name: "TPU_WORKER_ID", Value: "0"},
				{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
				{Name: "TPU_PROCESS_ADDRESSES", Value: "localhost:8471"},
			}

			secondContainer := pod.Spec.Containers[0].DeepCopy()
			secondContainer.Name = "ray-worker-container-2"
			secondContainer.Env = []corev1.EnvVar{
				{Name: "APP_ENV", Value: "worker-2"},
				{Name: "TPU_WORKER_ID", Value: tc.container1InitWorkerID},
				{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
				{Name: "TPU_PROCESS_ADDRESSES", Value: "localhost:8471"},
			}
			pod.Spec.Containers = append(pod.Spec.Containers, *secondContainer)

			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(pod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = pod

			testPodLister := setupInformer()
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

			admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
			assert.NoError(t, err)
			assert.NotNil(t, admissionResponse)
			assert.True(t, admissionResponse.Allowed)

			patchedPod := applyPatches(t, pod, admissionResponse.Patch)
			assert.Empty(t, patchedPod.Labels[legacyReplicaIndexLabelKey], "Legacy replicaIndex label should not be set on fast path")

			// Check Container 0
			counts0 := make(map[string]int)
			for _, env := range patchedPod.Spec.Containers[0].Env {
				counts0[env.Name]++
			}
			for envName, count := range counts0 {
				assert.Equal(t, 1, count, "Container 0: EnvVar %s appears %d times, expected exactly 1", envName, count)
			}
			val0, _, exists0 := getEnvironmentVariable("TPU_WORKER_ID", patchedPod.Spec.Containers[0])
			assert.True(t, exists0)
			assert.Equal(t, tc.expectedWorkerID0, val0)

			// Check Container 1
			counts1 := make(map[string]int)
			for _, env := range patchedPod.Spec.Containers[1].Env {
				counts1[env.Name]++
			}
			for envName, count := range counts1 {
				assert.Equal(t, 1, count, "Container 1: EnvVar %s appears %d times, expected exactly 1", envName, count)
			}
			val1, _, exists1 := getEnvironmentVariable("TPU_WORKER_ID", patchedPod.Spec.Containers[1])
			assert.True(t, exists1)
			assert.Equal(t, tc.expectedWorkerID1, val1)
		})
	}
}

func Test_MutatePod_TPU7x_SingleHost_WardenMutatingPrePopulatedDefaults_NoDuplicateEnvVars(t *testing.T) {
	// Single host TPU worker (1 host) with RayMultiHostIndexing: KubeRay sets
	// ray.io/worker-group-replica-index and omits ray.io/replica-host-index.
	pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu7x", "2x2x1", "4")
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[utils.RayWorkerReplicaIndexKey] = "2"

	pod.Spec.Containers[0].Env = []corev1.EnvVar{
		{Name: "TPU_WORKER_ID", Value: "0"},
		{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
		{Name: "TPU_PROCESS_ADDRESSES", Value: "localhost:8471"},
	}

	admissionReview := getTestAdmissionReview("Pod", "CREATE")
	jsonPod, _ := json.Marshal(pod)
	admissionReview.Request.Object.Raw = jsonPod
	admissionReview.Request.Object.Object = pod

	testPodLister := setupInformer()
	tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

	admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
	assert.NoError(t, err)
	assert.NotNil(t, admissionResponse)

	patchedPod := applyPatches(t, pod, admissionResponse.Patch)
	assert.Empty(t, patchedPod.Labels[legacyReplicaIndexLabelKey], "Legacy replicaIndex label should not be set on fast path")

	counts := make(map[string]int)
	for _, env := range patchedPod.Spec.Containers[0].Env {
		counts[env.Name]++
	}
	for envName, count := range counts {
		assert.Equal(t, 1, count, "Single-host: EnvVar %s appears %d times, expected exactly 1", envName, count)
	}
	valID, _, _ := getEnvironmentVariable("TPU_WORKER_ID", patchedPod.Spec.Containers[0])
	assert.Equal(t, "0", valID)
	valName, _, _ := getEnvironmentVariable("TPU_NAME", patchedPod.Spec.Containers[0])
	assert.Equal(t, "test-group-2", valName)
	valHostnames, _, _ := getEnvironmentVariable("TPU_WORKER_HOSTNAMES", patchedPod.Spec.Containers[0])
	assert.Equal(t, "localhost", valHostnames)
}

func Test_MutatePod_NonV7x_WardenMutatingPrePopulatedDefaults_NoDuplicateEnvVars(t *testing.T) {
	testCases := []struct {
		name        string
		accelerator string
		topology    string
		tpuResource string
	}{
		{
			name:        "v4",
			accelerator: "tpu-v4-podslice",
			topology:    "2x2x2",
			tpuResource: "4",
		},
		{
			name:        "v5e",
			accelerator: "tpu-v5-lite-podslice",
			topology:    "2x4",
			tpuResource: "4",
		},
		{
			name:        "v6e",
			accelerator: "tpu-v6e-slice",
			topology:    "2x4",
			tpuResource: "4",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", tc.accelerator, tc.topology, tc.tpuResource)
			if pod.Labels == nil {
				pod.Labels = make(map[string]string)
			}
			pod.Labels[utils.RayWorkerReplicaIndexKey] = "0"
			pod.Labels[utils.RayHostIndexKey] = "1"

			// Pre-populate container.Env with warden-mutating defaults and existing app env vars.
			pod.Spec.Containers[0].Env = []corev1.EnvVar{
				{Name: "APP_ENV_A", Value: "alpha"},
				{Name: "TPU_WORKER_ID", Value: "0"},
				{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
				{Name: "TPU_PROCESS_ADDRESSES", Value: "localhost:8471"},
				{Name: "APP_ENV_B", Value: "beta"},
			}

			admissionReview := getTestAdmissionReview("Pod", "CREATE")
			jsonPod, _ := json.Marshal(pod)
			admissionReview.Request.Object.Raw = jsonPod
			admissionReview.Request.Object.Object = pod

			testPodLister := setupInformer()
			tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

			admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
			assert.NoError(t, err)
			assert.NotNil(t, admissionResponse)
			assert.True(t, admissionResponse.Allowed)

			var patches []patch
			err = json.Unmarshal(admissionResponse.Patch, &patches)
			assert.NoError(t, err)

			foundWorkerIDReplace := false
			foundHostnamesReplace := false

			for _, p := range patches {
				path := p["path"].(string)
				op := p["op"].(string)

				if valMap, ok := p["value"].(map[string]interface{}); ok {
					name := valMap["name"]
					if name == "TPU_WORKER_ID" {
						if op == "replace" && path == "/spec/containers/0/env/1" {
							foundWorkerIDReplace = true
							assert.Equal(t, "1", valMap["value"])
						}
						assert.NotEqual(t, "/spec/containers/0/env/-", path, "TPU_WORKER_ID should NOT be appended to /env/-")
					}
					if name == "TPU_WORKER_HOSTNAMES" {
						if op == "replace" && path == "/spec/containers/0/env/2" {
							foundHostnamesReplace = true
							assert.NotEqual(t, "localhost", valMap["value"])
						}
						assert.NotEqual(t, "/spec/containers/0/env/-", path, "TPU_WORKER_HOSTNAMES should NOT be appended to /env/-")
					}
				}
			}

			assert.True(t, foundWorkerIDReplace, "Expected TPU_WORKER_ID replace patch at /spec/containers/0/env/1")
			assert.True(t, foundHostnamesReplace, "Expected TPU_WORKER_HOSTNAMES replace patch at /spec/containers/0/env/2")

			patchedPod := applyPatches(t, pod, admissionResponse.Patch)
			envVarCounts := make(map[string]int)
			for _, envVar := range patchedPod.Spec.Containers[0].Env {
				envVarCounts[envVar.Name]++
			}

			for envName, count := range envVarCounts {
				assert.Equal(t, 1, count, "EnvVar %s appears %d times in container.Env, expected exactly 1", envName, count)
			}

			for _, envVar := range patchedPod.Spec.Containers[0].Env {
				switch envVar.Name {
				case "TPU_WORKER_ID":
					assert.Equal(t, "1", envVar.Value)
				case "TPU_WORKER_HOSTNAMES":
					assert.Contains(t, envVar.Value, "test-group-0-0")
					assert.NotEqual(t, "localhost", envVar.Value)
				case "APP_ENV_A":
					assert.Equal(t, "alpha", envVar.Value)
				case "APP_ENV_B":
					assert.Equal(t, "beta", envVar.Value)
				}
			}
		})
	}
}

func Test_MutatePod_CustomTPUWorkerID_Preserved(t *testing.T) {
	pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x2", "4")
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[utils.RayWorkerReplicaIndexKey] = "0"
	pod.Labels[utils.RayHostIndexKey] = "1"

	// User specifies a custom non-default TPU_WORKER_ID ("42").
	pod.Spec.Containers[0].Env = []corev1.EnvVar{
		{Name: "APP_ENV", Value: "custom-app"},
		{Name: "TPU_WORKER_ID", Value: "42"},
		{Name: "TPU_WORKER_HOSTNAMES", Value: "localhost"},
		{Name: "TPU_PROCESS_ADDRESSES", Value: "localhost:8471"},
	}

	admissionReview := getTestAdmissionReview("Pod", "CREATE")
	jsonPod, _ := json.Marshal(pod)
	admissionReview.Request.Object.Raw = jsonPod
	admissionReview.Request.Object.Object = pod

	testPodLister := setupInformer()
	tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

	admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
	assert.NoError(t, err)
	assert.NotNil(t, admissionResponse)
	assert.True(t, admissionResponse.Allowed)

	var patches []patch
	err = json.Unmarshal(admissionResponse.Patch, &patches)
	assert.NoError(t, err)

	for _, p := range patches {
		if valMap, ok := p["value"].(map[string]interface{}); ok {
			assert.NotEqual(t, "TPU_WORKER_ID", valMap["name"], "Custom TPU_WORKER_ID should NOT be modified by patches")
		}
	}

	patchedPod := applyPatches(t, pod, admissionResponse.Patch)
	counts := make(map[string]int)
	for _, env := range patchedPod.Spec.Containers[0].Env {
		counts[env.Name]++
	}
	for envName, count := range counts {
		assert.Equal(t, 1, count, "EnvVar %s appears %d times, expected exactly 1", envName, count)
	}

	val, _, exists := getEnvironmentVariable("TPU_WORKER_ID", patchedPod.Spec.Containers[0])
	assert.True(t, exists)
	assert.Equal(t, "42", val, "Custom TPU_WORKER_ID must be preserved")
}

func Test_MutatePod_MultiSlice_MegascaleVars_InjectionAndPreservation(t *testing.T) {
	t.Run("injection and in-place replacement of empty placeholder", func(t *testing.T) {
		pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x2", "4")
		if pod.Labels == nil {
			pod.Labels = make(map[string]string)
		}
		pod.Labels[utils.RayWorkerReplicaIndexKey] = "1"
		pod.Labels[utils.RayHostIndexKey] = "0"

		pod.Spec.Containers[0].Env = []corev1.EnvVar{
			{Name: "APP_ENV", Value: "multi-slice-app"},
			{Name: "MEGASCALE_NUM_SLICES", Value: "2"},
			{Name: "MEGASCALE_SLICE_ID", Value: ""}, // empty placeholder to be replaced in-place
		}

		admissionReview := getTestAdmissionReview("Pod", "CREATE")
		jsonPod, _ := json.Marshal(pod)
		admissionReview.Request.Object.Raw = jsonPod
		admissionReview.Request.Object.Object = pod

		testPodLister := setupInformer()
		tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

		admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
		assert.NoError(t, err)
		assert.NotNil(t, admissionResponse)
		assert.True(t, admissionResponse.Allowed)

		var patches []patch
		err = json.Unmarshal(admissionResponse.Patch, &patches)
		assert.NoError(t, err)

		foundSliceIDReplace := false
		for _, p := range patches {
			path := p["path"].(string)
			op := p["op"].(string)
			if valMap, ok := p["value"].(map[string]interface{}); ok {
				if valMap["name"] == "MEGASCALE_SLICE_ID" {
					if op == "replace" && path == "/spec/containers/0/env/2" {
						foundSliceIDReplace = true
						assert.Equal(t, "1", valMap["value"])
					}
				}
			}
		}
		assert.True(t, foundSliceIDReplace, "Expected MEGASCALE_SLICE_ID replace patch at index 2")

		patchedPod := applyPatches(t, pod, admissionResponse.Patch)
		counts := make(map[string]int)
		for _, env := range patchedPod.Spec.Containers[0].Env {
			counts[env.Name]++
		}
		for envName, count := range counts {
			assert.Equal(t, 1, count, "EnvVar %s appears %d times, expected exactly 1", envName, count)
		}

		sliceID, _, exists := getEnvironmentVariable("MEGASCALE_SLICE_ID", patchedPod.Spec.Containers[0])
		assert.True(t, exists)
		assert.Equal(t, "1", sliceID)

		coordAddr, _, exists := getEnvironmentVariable("MEGASCALE_COORDINATOR_ADDRESS", patchedPod.Spec.Containers[0])
		assert.True(t, exists)
		assert.Equal(t, fmt.Sprintf("test-group-0-0.test-cluster-%s", utils.HeadlessServiceSuffix), coordAddr)

		port, _, exists := getEnvironmentVariable("MEGASCALE_PORT", patchedPod.Spec.Containers[0])
		assert.True(t, exists)
		assert.Equal(t, "8081", port)
	})

	t.Run("preservation of user-specified custom megascale vars", func(t *testing.T) {
		pod := getTestTPUWorker("test-cluster", "test-group", "test-namespace", "tpu-v4-podslice", "2x2x2", "4")
		if pod.Labels == nil {
			pod.Labels = make(map[string]string)
		}
		pod.Labels[utils.RayWorkerReplicaIndexKey] = "1"
		pod.Labels[utils.RayHostIndexKey] = "0"

		pod.Spec.Containers[0].Env = []corev1.EnvVar{
			{Name: "MEGASCALE_NUM_SLICES", Value: "2"},
			{Name: "MEGASCALE_SLICE_ID", Value: "7"},
			{Name: "MEGASCALE_COORDINATOR_ADDRESS", Value: "custom-coordinator.service:9999"},
			{Name: "MEGASCALE_PORT", Value: "8888"},
		}

		admissionReview := getTestAdmissionReview("Pod", "CREATE")
		jsonPod, _ := json.Marshal(pod)
		admissionReview.Request.Object.Raw = jsonPod
		admissionReview.Request.Object.Object = pod

		testPodLister := setupInformer()
		tpuWebhookServer := NewTPUWebhookServer(testPodLister, setupNodeInformer())

		admissionResponse, err := tpuWebhookServer.mutatePod(admissionReview)
		assert.NoError(t, err)
		assert.NotNil(t, admissionResponse)
		assert.True(t, admissionResponse.Allowed)

		var patches []patch
		err = json.Unmarshal(admissionResponse.Patch, &patches)
		assert.NoError(t, err)

		for _, p := range patches {
			if valMap, ok := p["value"].(map[string]interface{}); ok {
				name := valMap["name"]
				assert.NotEqual(t, "MEGASCALE_SLICE_ID", name, "Custom MEGASCALE_SLICE_ID must not be modified")
				assert.NotEqual(t, "MEGASCALE_COORDINATOR_ADDRESS", name, "Custom MEGASCALE_COORDINATOR_ADDRESS must not be modified")
				assert.NotEqual(t, "MEGASCALE_PORT", name, "Custom MEGASCALE_PORT must not be modified")
			}
		}

		patchedPod := applyPatches(t, pod, admissionResponse.Patch)
		counts := make(map[string]int)
		for _, env := range patchedPod.Spec.Containers[0].Env {
			counts[env.Name]++
		}
		for envName, count := range counts {
			assert.Equal(t, 1, count, "EnvVar %s appears %d times, expected exactly 1", envName, count)
		}

		sliceID, _, exists := getEnvironmentVariable("MEGASCALE_SLICE_ID", patchedPod.Spec.Containers[0])
		assert.True(t, exists)
		assert.Equal(t, "7", sliceID)

		coordAddr, _, exists := getEnvironmentVariable("MEGASCALE_COORDINATOR_ADDRESS", patchedPod.Spec.Containers[0])
		assert.True(t, exists)
		assert.Equal(t, "custom-coordinator.service:9999", coordAddr)

		port, _, exists := getEnvironmentVariable("MEGASCALE_PORT", patchedPod.Spec.Containers[0])
		assert.True(t, exists)
		assert.Equal(t, "8888", port)
	})
}

func Test_ApplyPatches_ValueFrom(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "test-container",
					Env: []corev1.EnvVar{
						{Name: "EXISTING", Value: "existing-val"},
					},
				},
			},
		},
	}

	patchJSON := []byte(`[
		{
			"op": "add",
			"path": "/spec/containers/0/env/-",
			"value": {
				"name": "FIELD_REF_VAR",
				"valueFrom": {
					"fieldRef": {
						"fieldPath": "status.podIP"
					}
				}
			}
		}
	]`)

	patchedPod := applyPatches(t, pod, patchJSON)
	assert.Len(t, patchedPod.Spec.Containers[0].Env, 2)
	envVar := patchedPod.Spec.Containers[0].Env[1]
	assert.Equal(t, "FIELD_REF_VAR", envVar.Name)
	assert.NotNil(t, envVar.ValueFrom)
	assert.NotNil(t, envVar.ValueFrom.FieldRef)
	assert.Equal(t, "status.podIP", envVar.ValueFrom.FieldRef.FieldPath)
}

func Test_SliceScheduler_MutatePod_And_Validate(t *testing.T) {
	t.Run("mutatePod skips affinity injection for slice-scheduler pod", func(t *testing.T) {
		pod := getTestTPUWorker("test-cluster", "tpu-group", "default", "tpu7x", "2x2x2", "4")
		pod.Labels[utils.RayWorkerReplicaIndexKey] = "0"
		pod.Labels[utils.RayHostIndexKey] = "1"
		pod.Spec.SchedulerName = sliceSchedulerName

		admissionReview := getTestAdmissionReview("Pod", "CREATE")
		jsonPod, _ := json.Marshal(pod)
		admissionReview.Request.Object.Raw = jsonPod
		admissionReview.Request.Object.Object = pod

		tpuWebhookServer := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		resp, err := tpuWebhookServer.mutatePod(admissionReview)
		assert.NoError(t, err)
		assert.True(t, resp.Allowed)

		var patches []patch
		assert.NoError(t, json.Unmarshal(resp.Patch, &patches))

		var foundAffinity bool
		for _, p := range patches {
			if p["path"] == "/spec/affinity" {
				foundAffinity = true
			}
		}
		assert.False(t, foundAffinity, "Expected /spec/affinity NOT to be injected for slice-scheduler pod")
	})

	t.Run("validateRayCluster skips subslice affinity check for slice-scheduler worker group", func(t *testing.T) {
		rc := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "rc-test", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName:  "tpu-group",
						NumOfHosts: 2,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									tpuSubsliceTopologyAnnotation: "2x2x2",
								},
							},
							Spec: corev1.PodSpec{
								SchedulerName: sliceSchedulerName,
								NodeSelector: map[string]string{
									gkeTPUAcceleratorLabel: "tpu7x",
									tpuTopologyLabel:       "2x2x2",
								},
								Containers: []corev1.Container{
									{
										Name: "ray-worker",
										Resources: corev1.ResourceRequirements{
											Limits: corev1.ResourceList{
												tpuResourceName: resource.MustParse("4"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		tpuWebhookServer := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		arRC := getTestAdmissionReview("RayCluster", "CREATE")
		arRC.Request.Object.Raw, _ = json.Marshal(rc)
		respRC, err := tpuWebhookServer.validateRayCluster(arRC)
		assert.NoError(t, err)
		assert.True(t, respRC.Allowed)
		assert.Empty(t, respRC.Warnings)
	})
}

func Test_getPodTopology(t *testing.T) {
	tests := []struct {
		name         string
		annotations  map[string]string
		nodeSelector map[string]string
		expected     string
	}{
		{
			name:         "prefers subslice annotation over gke-tpu-topology nodeSelector",
			annotations:  map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"},
			nodeSelector: map[string]string{tpuTopologyLabel: "4x4x4"},
			expected:     "2x2x2",
		},
		{
			name:         "falls back to gke-tpu-topology nodeSelector when annotation absent",
			nodeSelector: map[string]string{tpuTopologyLabel: "2x2x2"},
			expected:     "2x2x2",
		},
		{
			name:         "empty subslice annotation takes precedence over nodeSelector",
			annotations:  map[string]string{tpuSubsliceTopologyAnnotation: ""},
			nodeSelector: map[string]string{tpuTopologyLabel: "2x2x2"},
			expected:     "",
		},
		{
			name:     "nil maps return empty string",
			expected: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, getPodTopology(tc.annotations, tc.nodeSelector))
		})
	}
}

func Test_requiresNodeLabel(t *testing.T) {
	reqNodeAffinity := func(terms ...corev1.NodeSelectorTerm) *corev1.Affinity {
		return &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: terms,
				},
			},
		}
	}
	exprTerm := func(exprs ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: exprs}
	}

	tests := []struct {
		name     string
		spec     corev1.PodSpec
		expected bool
	}{
		{
			name:     "empty podSpec returns false",
			spec:     corev1.PodSpec{},
			expected: false,
		},
		{
			name: "present non-empty in nodeSelector returns true",
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{
					gkeTPUSliceLabel: "slice-0",
					tpuTopologyLabel: "2x2x2",
				},
			},
			expected: true,
		},
		{
			name: "empty value in nodeSelector returns false",
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{gkeTPUSliceLabel: ""},
			},
			expected: false,
		},
		{
			name: "present in nodeSelector returns true even when nodeAffinity omits key",
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{gkeTPUSliceLabel: "slice-0"},
				Affinity: reqNodeAffinity(exprTerm(corev1.NodeSelectorRequirement{
					Key:      gkeNodePoolLabel,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"pool-a"},
				})),
			},
			expected: true,
		},
		{
			name:     "non-nil Affinity with nil NodeAffinity returns false",
			spec:     corev1.PodSpec{Affinity: &corev1.Affinity{}},
			expected: false,
		},
		{
			name: "preferred-only NodeAffinity returns false",
			spec: corev1.PodSpec{
				Affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
							{
								Weight: 1,
								Preference: exprTerm(corev1.NodeSelectorRequirement{
									Key:      gkeTPUSliceLabel,
									Operator: corev1.NodeSelectorOpExists,
								}),
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name:     "empty NodeSelectorTerms returns false",
			spec:     corev1.PodSpec{Affinity: reqNodeAffinity()},
			expected: false,
		},
		{
			name:     "empty MatchExpressions inside term returns false",
			spec:     corev1.PodSpec{Affinity: reqNodeAffinity(exprTerm())},
			expected: false,
		},
		{
			name: "multi-expression ANDed term with target key second returns true",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(
					corev1.NodeSelectorRequirement{
						Key:      gkeTPUAcceleratorLabel,
						Operator: corev1.NodeSelectorOpExists,
					},
					corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"slice-0", "slice-1"},
					},
				)),
			},
			expected: true,
		},
		{
			name: "In with empty values slice returns false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{},
				})),
			},
			expected: false,
		},
		{
			name: "In with empty string value returns false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{""},
				})),
			},
			expected: false,
		},
		{
			name: "In with mixed empty and non-empty values returns false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"slice-0", ""},
				})),
			},
			expected: false,
		},
		{
			name: "single term with Exists returns true",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpExists,
				})),
			},
			expected: true,
		},
		{
			name: "different key with Exists returns false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(corev1.NodeSelectorRequirement{
					Key:      gkeNodePoolLabel,
					Operator: corev1.NodeSelectorOpExists,
				})),
			},
			expected: false,
		},
		{
			name: "NotIn, DoesNotExist, Gt, and Lt operators return false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(exprTerm(
					corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpNotIn,
						Values:   []string{"slice-0"},
					},
					corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpDoesNotExist,
					},
					corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpGt,
						Values:   []string{"1"},
					},
					corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpLt,
						Values:   []string{"2"},
					},
				)),
			},
			expected: false,
		},
		{
			name: "multiple ORed terms all requiring key via In and Exists return true",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(
					exprTerm(corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"slice-0"},
					}),
					exprTerm(corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpExists,
					}),
				),
			},
			expected: true,
		},
		{
			name: "multiple ORed terms where second term omits key return false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(
					exprTerm(corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"slice-0"},
					}),
					exprTerm(corev1.NodeSelectorRequirement{
						Key:      gkeNodePoolLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"static-pool"},
					}),
				),
			},
			expected: false,
		},
		{
			name: "multiple ORed terms where first term omits key return false",
			spec: corev1.PodSpec{
				Affinity: reqNodeAffinity(
					exprTerm(corev1.NodeSelectorRequirement{
						Key:      gkeNodePoolLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"static-pool"},
					}),
					exprTerm(corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpExists,
					}),
				),
			},
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, requiresNodeLabel(&tc.spec, gkeTPUSliceLabel))
		})
	}
}

func Test_targetsDynamicSlice(t *testing.T) {
	sliceInAffinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      gkeTPUSliceLabel,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"slice-0", "slice-1"},
							},
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		annotations map[string]string
		spec        corev1.PodSpec
		expected    bool
	}{
		{
			name: "pinned gke-tpu-slice without subslice annotation returns false",
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{
					gkeTPUSliceLabel: "slice-0",
					tpuTopologyLabel: "2x2x2",
				},
			},
			expected: false,
		},
		{
			name: "gke-tpu-slice without subslice annotation or gke-tpu-topology returns false",
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{
					gkeTPUSliceLabel: "slice-0",
				},
			},
			expected: false,
		},
		{
			name:        "pinned gke-tpu-slice with matching subslice annotation returns true",
			annotations: map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"},
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{
					gkeTPUSliceLabel: "slice-0",
					tpuTopologyLabel: "2x2x2",
				},
			},
			expected: true,
		},
		{
			name:        "nodeAffinity gke-tpu-slice In with matching subslice annotation returns true",
			annotations: map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"},
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{tpuTopologyLabel: "2x2x2"},
				Affinity:     sliceInAffinity,
			},
			expected: true,
		},
		{
			name:        "empty subslice annotation with gke-tpu-topology returns false",
			annotations: map[string]string{tpuSubsliceTopologyAnnotation: ""},
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{
					gkeTPUSliceLabel: "slice-0",
					tpuTopologyLabel: "2x2x2",
				},
			},
			expected: false,
		},
		{
			name:        "gke-tpu-slice with subslice annotation but missing gke-tpu-topology returns false",
			annotations: map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"},
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{gkeTPUSliceLabel: "slice-0"},
			},
			expected: false,
		},
		{
			name:        "gke-tpu-slice carving smaller subslice from larger gke-tpu-topology returns false",
			annotations: map[string]string{tpuSubsliceTopologyAnnotation: "4x4x4"},
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{
					gkeTPUSliceLabel: "superslice-0",
					tpuTopologyLabel: "4x4x8",
				},
			},
			expected: false,
		},
		{
			name:        "static pool without gke-tpu-slice returns false",
			annotations: map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"},
			spec: corev1.PodSpec{
				NodeSelector: map[string]string{tpuTopologyLabel: "2x2x2"},
			},
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, targetsDynamicSlice(tc.annotations, &tc.spec))
		})
	}
}

func Test_DynamicSlicing_DefaultScheduler_MutatePod_And_Validate(t *testing.T) {
	assertAffinityTopologyKey := func(t *testing.T, affinity *corev1.Affinity, expectedKey string) {
		t.Helper()
		require.NotNil(t, affinity)
		require.NotNil(t, affinity.PodAffinity)
		require.Len(t, affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
		assert.Equal(
			t, expectedKey,
			affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].TopologyKey,
		)
		require.NotNil(t, affinity.PodAntiAffinity)
		require.Len(t, affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 2)
		assert.Equal(
			t, expectedKey,
			affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].TopologyKey,
		)
		assert.Equal(
			t, expectedKey,
			affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[1].TopologyKey,
		)
	}

	makeIndexedPod := func(cluster, group, topo, chips string, repIdx, hostIdx int) *corev1.Pod {
		pod := getTestTPUWorker(cluster, group, "default", "tpu7x", topo, chips)
		pod.Labels[utils.RayWorkerReplicaNameKey] = fmt.Sprintf("%s-rep%d", group, repIdx)
		pod.Labels[utils.RayWorkerReplicaIndexKey] = strconv.Itoa(repIdx)
		pod.Labels[utils.RayHostIndexKey] = strconv.Itoa(hostIdx)
		return pod
	}

	makeWorkerGroup := func(
		name string, numHosts int32, annotations, nodeSelector map[string]string, affinity *corev1.Affinity,
	) rayv1.WorkerGroupSpec {
		return rayv1.WorkerGroupSpec{
			GroupName:  name,
			NumOfHosts: numHosts,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
				Spec: corev1.PodSpec{
					NodeSelector: nodeSelector,
					Affinity:     affinity,
					Containers: []corev1.Container{{
						Name: "ray-worker",
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{tpuResourceName: resource.MustParse("4")},
						},
					}},
				},
			},
		}
	}

	validateCluster := func(
		t *testing.T, server *TPUWebhookServer, rc *rayv1.RayCluster,
	) *admissionv1.AdmissionResponse {
		t.Helper()
		ar := getTestAdmissionReview("RayCluster", "CREATE")
		var err error
		ar.Request.Object.Raw, err = json.Marshal(rc)
		require.NoError(t, err)
		resp, err := server.validateRayCluster(ar)
		require.NoError(t, err)
		return resp
	}

	mutateWorker := func(t *testing.T, server *TPUWebhookServer, pod *corev1.Pod) (*corev1.Pod, error) {
		t.Helper()
		ar := getTestAdmissionReview("Pod", "CREATE")
		raw, err := json.Marshal(pod)
		require.NoError(t, err)
		ar.Request.Object.Raw = raw
		ar.Request.Object.Object = pod
		resp, err := server.mutatePod(ar)
		if err != nil {
			return nil, err
		}
		require.True(t, resp.Allowed)
		return applyPatches(t, pod, resp.Patch), nil
	}

	// Nodes shared across two 2x2x2 slices inside one 4x4x4 subblock. Static discovery on these
	// nodes resolves gce-topology-subblock or fails as ambiguous, proving Dynamic Slicing bypasses it.
	buildTwoActiveSliceNodes := func() []*corev1.Node {
		nodes := make([]*corev1.Node, 0, 4)
		for i := range 4 {
			nodes = append(nodes, &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("ds-node-%d", i),
					Labels: map[string]string{
						gkeNodePoolLabel:         "ds-pool-0",
						gkeTPUAcceleratorLabel:   "tpu7x",
						tpuTopologyLabel:         "2x2x2",
						gkeTPUSliceLabel:         fmt.Sprintf("slice-%d", i/2),
						gceTopologyBlockLabel:    "block-1",
						gceTopologySubblockLabel: "subblock-1",
						gceTopologyHostLabel:     fmt.Sprintf("host-%d", i),
					},
				},
			})
		}
		return nodes
	}

	t.Run("pinned two-group RayCluster validates and scopes affinity to gke-tpu-slice", func(t *testing.T) {
		rc := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "pinned-two-group", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("src-slice", 2, map[string]string{
						tpuSubsliceTopologyAnnotation: "2x2x2",
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-0",
					}, nil),
					makeWorkerGroup("dst-slice", 2, map[string]string{
						tpuSubsliceTopologyAnnotation: "2x2x2",
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-1",
					}, nil),
				},
			},
		}

		// Empty node lister proves validateRayCluster skips checkSubsliceAffinity (otherwise emits zero-nodes warning).
		emptyServer := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		respEmpty := validateCluster(t, emptyServer, rc)
		assert.True(t, respEmpty.Allowed, "expected RayCluster admission: %+v", respEmpty.Result)
		assert.Empty(t, respEmpty.Warnings)

		// Active nodes in lister prove mutatePod skips static gce-topology-subblock discovery for both groups.
		nodeServer := NewTPUWebhookServer(setupInformer(), setupNodeInformer(buildTwoActiveSliceNodes()...))
		respNodes := validateCluster(t, nodeServer, rc)
		assert.True(t, respNodes.Allowed)
		assert.Empty(t, respNodes.Warnings)

		for _, grp := range []struct{ name, slice string }{
			{name: "src-slice", slice: "slice-0"},
			{name: "dst-slice", slice: "slice-1"},
		} {
			for hostIdx := range 2 {
				pod := makeIndexedPod("pinned-two-group", grp.name, "2x2x2", "4", 0, hostIdx)
				pod.Annotations = map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"}
				pod.Spec.NodeSelector[gkeTPUSliceLabel] = grp.slice
				patched, err := mutateWorker(t, nodeServer, pod)
				require.NoError(t, err)
				assertAffinityTopologyKey(t, patched.Spec.Affinity, gkeTPUSliceLabel)
				assert.Equal(t, fmt.Sprintf("%s-0-%d", grp.name, hostIdx), patched.Spec.Hostname)
				assert.Equal(t, "pinned-two-group-headless", patched.Spec.Subdomain)
			}
		}
	})

	t.Run("multi-slice nodeAffinity In and Exists preserve NodeAffinity and scope to gke-tpu-slice", func(t *testing.T) {
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer(buildTwoActiveSliceNodes()...))
		cases := []struct {
			name string
			req  corev1.NodeSelectorRequirement
		}{
			{
				name: "In",
				req: corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"slice-0", "slice-1"},
				},
			},
			{
				name: "Exists",
				req: corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpExists,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				affinity := &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{{
								MatchExpressions: []corev1.NodeSelectorRequirement{tc.req},
							}},
						},
					},
				}
				rc := &rayv1.RayCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "ms-cluster", Namespace: "default"},
					Spec: rayv1.RayClusterSpec{
						WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
							makeWorkerGroup("tpu-wg", 2, map[string]string{
								tpuSubsliceTopologyAnnotation: "2x2x2",
							}, map[string]string{
								gkeTPUAcceleratorLabel: "tpu7x",
								tpuTopologyLabel:       "2x2x2",
							}, affinity),
						},
					},
				}
				respRC := validateCluster(t, server, rc)
				assert.True(t, respRC.Allowed, "expected admission: %+v", respRC.Result)
				assert.Empty(t, respRC.Warnings)

				for repIdx := range 2 {
					pod := makeIndexedPod("ms-cluster", "tpu-wg", "2x2x2", "4", repIdx, 0)
					pod.Annotations = map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"}
					pod.Spec.Affinity = affinity.DeepCopy()
					patched, err := mutateWorker(t, server, pod)
					require.NoError(t, err)
					assert.Equal(t, affinity.NodeAffinity, patched.Spec.Affinity.NodeAffinity)
					assertAffinityTopologyKey(t, patched.Spec.Affinity, gkeTPUSliceLabel)
				}
			})
		}
	})

	t.Run("ORed NodeSelectorTerms and non-matching slice affinity fall back cleanly", func(t *testing.T) {
		sliceNodes := buildTwoActiveSliceNodes()
		reqAffinity := func(terms ...corev1.NodeSelectorTerm) *corev1.Affinity {
			return &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: terms,
					},
				},
			}
		}

		// All ORed terms require gke-tpu-slice with matching slice-topology -> uses gke-tpu-slice.
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		podAll := makeIndexedPod("ored-all", "wg", "2x2x2", "4", 0, 0)
		podAll.Annotations = map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"}
		podAll.Spec.Affinity = reqAffinity(
			corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: gkeTPUSliceLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"slice-0"}},
			}},
			corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: gkeTPUSliceLabel, Operator: corev1.NodeSelectorOpExists},
			}},
		)
		patchedAll, err := mutateWorker(t, server, podAll)
		require.NoError(t, err)
		assertAffinityTopologyKey(t, patchedAll.Spec.Affinity, gkeTPUSliceLabel)

		// Second ORed term omits gke-tpu-slice -> falls back to gke-nodepool and runs checkSubsliceAffinity.
		fallbackAff := reqAffinity(
			corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: gkeTPUSliceLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"slice-0"}},
			}},
			corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: gkeNodePoolLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"static"}},
			}},
		)
		podFallback := makeIndexedPod("neg-ds", "wg", "2x2x2", "4", 0, 0)
		podFallback.Spec.Affinity = fallbackAff.DeepCopy()
		patchedFallback, err := mutateWorker(t, server, podFallback)
		require.NoError(t, err)
		assertAffinityTopologyKey(t, patchedFallback.Spec.Affinity, gkeNodePoolLabel)

		serverWithNodes := NewTPUWebhookServer(setupInformer(), setupNodeInformer(sliceNodes...))
		rcFallback := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "neg-ds-val", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, map[string]string{
						tpuSubsliceTopologyAnnotation: "2x2x2",
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
					}, fallbackAff),
				},
			},
		}
		respRC := validateCluster(t, serverWithNodes, rcFallback)
		assert.False(t, respRC.Allowed)
		assert.Contains(t, respRC.Result.Message, "ambiguous subslice")
	})

	t.Run("explicit user PodAffinity GKE topologyKey takes precedence over gke-tpu-slice", func(t *testing.T) {
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer(buildTwoActiveSliceNodes()...))
		const customKey = "cloud.google.com/custom-slice-domain"
		for _, tc := range []struct{ name, userKey, wantKey string }{
			{name: "custom_gke_key", userKey: customKey, wantKey: customKey},
			{name: "explicit_nodepool", userKey: gkeNodePoolLabel, wantKey: gkeNodePoolLabel},
			{name: "non_gke_key_ignored", userKey: "kubernetes.io/hostname", wantKey: gkeTPUSliceLabel},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pod := makeIndexedPod("custom-key", "wg", "2x2x2", "4", 0, 0)
				pod.Annotations = map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"}
				pod.Spec.NodeSelector[gkeTPUSliceLabel] = "slice-0"
				pod.Spec.Affinity = &corev1.Affinity{
					PodAffinity: &corev1.PodAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
							{TopologyKey: tc.userKey},
						},
					},
				}

				patched, err := mutateWorker(t, server, pod)
				require.NoError(t, err)
				require.NotNil(t, patched.Spec.Affinity)
				require.Len(t, patched.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 2)
				assert.Equal(
					t, tc.wantKey,
					patched.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[1].TopologyKey,
				)
				require.Len(t, patched.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 2)
				assert.Equal(
					t, tc.wantKey,
					patched.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].TopologyKey,
				)
			})
		}
	})

	t.Run("single-host and multi-host regression guards preserve validation and controller skips", func(t *testing.T) {
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())

		// Single-host Dynamic Slicing pod skips affinity and hostname injection with or without slice-topology.
		for _, tc := range []struct {
			name        string
			annotations map[string]string
		}{
			{
				name:        "with_slice_topology",
				annotations: map[string]string{tpuSubsliceTopologyAnnotation: "2x2x1"},
			},
			{
				name: "without_slice_topology",
			},
		} {
			t.Run("single_host_"+tc.name, func(t *testing.T) {
				rcSingle := &rayv1.RayCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "single-host-ds", Namespace: "default"},
					Spec: rayv1.RayClusterSpec{
						WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
							makeWorkerGroup("wg", 1, tc.annotations, map[string]string{
								gkeTPUAcceleratorLabel: "tpu7x",
								tpuTopologyLabel:       "2x2x1",
								gkeTPUSliceLabel:       "slice-single",
							}, nil),
						},
					},
				}
				respSingle := validateCluster(t, server, rcSingle)
				assert.True(t, respSingle.Allowed, "expected single-host admission: %+v", respSingle.Result)
				assert.Empty(t, respSingle.Warnings)

				podSingle := getTestTPUWorker("single-host-ds", "wg", "default", "tpu7x", "2x2x1", "4")
				podSingle.Annotations = tc.annotations
				podSingle.Spec.NodeSelector[gkeTPUSliceLabel] = "slice-single"
				podSingle.Labels[utils.RayWorkerReplicaIndexKey] = "0"
				patchedSingle, err := mutateWorker(t, server, podSingle)
				require.NoError(t, err)
				assert.Nil(t, patchedSingle.Spec.Affinity)
				assert.Empty(t, patchedSingle.Spec.Hostname)
				assert.Empty(t, patchedSingle.Spec.Subdomain)
			})
		}

		// validateRayCluster still enforces checkWorkersMatchTopology when gke-tpu-slice is set.
		rcMismatch := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-slice-hosts", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 4, map[string]string{
						tpuSubsliceTopologyAnnotation: "2x2x2",
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-0",
					}, nil),
				},
			},
		}
		respMismatch := validateCluster(t, server, rcMismatch)
		assert.False(t, respMismatch.Allowed)
		assert.Contains(
			t, respMismatch.Result.Message, "Number of workers in worker group not equal to specified topology",
		)

		// Kueue TAS, scheduling gate, slice-scheduler, and skip annotation bypass slice-topology checks and affinity.
		for _, tc := range []struct {
			name        string
			groupAnn    map[string]string
			scheduler   string
			skipCluster bool
			mutatePod   func(*corev1.Pod)
		}{
			{
				name:     "group_kueue_tas",
				groupAnn: map[string]string{kueuev1beta2.PodSetRequiredTopologyAnnotation: gceTopologyBlockLabel},
				mutatePod: func(p *corev1.Pod) {
					p.Annotations = map[string]string{
						kueuev1beta2.PodSetRequiredTopologyAnnotation: gceTopologyBlockLabel,
					}
				},
			},
			{
				name:        "pod_kueue_scheduling_gate",
				skipCluster: true,
				mutatePod: func(p *corev1.Pod) {
					p.Spec.SchedulingGates = []corev1.PodSchedulingGate{
						{Name: kueuev1beta2.TopologySchedulingGate},
					}
				},
			},
			{
				name:      "slice_scheduler",
				scheduler: sliceSchedulerName,
				mutatePod: func(p *corev1.Pod) { p.Spec.SchedulerName = sliceSchedulerName },
			},
			{
				name:     "group_skip_check",
				groupAnn: map[string]string{skipTPUWebhookCheckAnnotation: "true"},
				mutatePod: func(p *corev1.Pod) {
					p.Annotations = map[string]string{skipTPUWebhookCheckAnnotation: "true"}
				},
			},
		} {
			t.Run("bypass_"+tc.name, func(t *testing.T) {
				if !tc.skipCluster {
					wg := makeWorkerGroup("wg", 2, tc.groupAnn, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-0",
					}, nil)
					wg.Template.Spec.SchedulerName = tc.scheduler
					rc := &rayv1.RayCluster{
						ObjectMeta: metav1.ObjectMeta{Name: "unchanged-ds", Namespace: "default"},
						Spec:       rayv1.RayClusterSpec{WorkerGroupSpecs: []rayv1.WorkerGroupSpec{wg}},
					}
					resp := validateCluster(t, server, rc)
					assert.True(t, resp.Allowed, "expected bypass admission for %s: %+v", tc.name, resp.Result)
					assert.Empty(t, resp.Warnings)
				}

				pod := makeIndexedPod("unchanged-ds", "wg", "2x2x2", "4", 0, 0)
				pod.Spec.NodeSelector[gkeTPUSliceLabel] = "slice-0"
				tc.mutatePod(pod)
				patched, err := mutateWorker(t, server, pod)
				require.NoError(t, err, tc.name)
				assert.Nil(t, patched.Spec.Affinity, tc.name)
			})
		}

		// Static multi-host TPU pod (no gke-tpu-slice) keeps gke-nodepool topologyKey.
		rcStatic := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "static-tpu", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, nil, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
					}, nil),
				},
			},
		}
		respStatic := validateCluster(t, server, rcStatic)
		assert.True(t, respStatic.Allowed, "expected static multi-host admission: %+v", respStatic.Result)
		assert.Empty(t, respStatic.Warnings)

		podStatic := makeIndexedPod("static-tpu", "wg", "2x2x2", "4", 0, 0)
		patchedStatic, err := mutateWorker(t, server, podStatic)
		require.NoError(t, err)
		assertAffinityTopologyKey(t, patchedStatic.Spec.Affinity, gkeNodePoolLabel)
	})

	t.Run("validateRayCluster rejects multi-host gke-tpu-slice without slice-topology annotation", func(t *testing.T) {
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		sliceAffinity := func(req corev1.NodeSelectorRequirement) *corev1.Affinity {
			return &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{req},
						}},
					},
				},
			}
		}

		for _, tc := range []struct {
			name       string
			clusterAnn map[string]string
			groups     []rayv1.WorkerGroupSpec
		}{
			{
				// KubeRay copies only Pod template annotations to Pods, so injectAffinity never sees this.
				name:       "cluster_level_skip_check",
				clusterAnn: map[string]string{skipTPUWebhookCheckAnnotation: "true"},
				groups: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, nil, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-0",
					}, nil),
				},
			},
			{
				name: "pinned_node_selector",
				groups: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, nil, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-0",
					}, nil),
				},
			},
			{
				name: "node_affinity_in",
				groups: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, nil, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
					}, sliceAffinity(corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"slice-0", "slice-1"},
					})),
				},
			},
			{
				name: "node_affinity_exists",
				groups: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, nil, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
					}, sliceAffinity(corev1.NodeSelectorRequirement{
						Key:      gkeTPUSliceLabel,
						Operator: corev1.NodeSelectorOpExists,
					})),
				},
			},
			{
				name: "bypassed_group_does_not_skip_subsequent_unannotated_group",
				groups: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("kueue-wg", 2, map[string]string{
						kueuev1beta2.PodSetRequiredTopologyAnnotation: gceTopologyBlockLabel,
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-0",
					}, nil),
					makeWorkerGroup("defsched-wg", 2, nil, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "2x2x2",
						gkeTPUSliceLabel:       "slice-1",
					}, nil),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rc := &rayv1.RayCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "missing-slice-topo",
						Namespace:   "default",
						Annotations: tc.clusterAnn,
					},
					Spec: rayv1.RayClusterSpec{WorkerGroupSpecs: tc.groups},
				}
				resp := validateCluster(t, server, rc)
				assert.False(t, resp.Allowed)
				assert.Contains(t, resp.Result.Message, gkeTPUSliceLabel)
				assert.Contains(t, resp.Result.Message, tpuSubsliceTopologyAnnotation)
				assert.Contains(t, resp.Result.Message, tpuTopologyLabel)
			})
		}
	})

	t.Run("mutatePod rejects multi-host gke-tpu-slice without slice-topology annotation", func(t *testing.T) {
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		sliceAffinity := func(req corev1.NodeSelectorRequirement) *corev1.Affinity {
			return &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{req},
						}},
					},
				},
			}
		}

		for _, tc := range []struct {
			name     string
			slice    string
			affinity *corev1.Affinity
		}{
			{
				name:  "pinned_node_selector",
				slice: "slice-0",
			},
			{
				name: "node_affinity_in",
				affinity: sliceAffinity(corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"slice-0", "slice-1"},
				}),
			},
			{
				name: "node_affinity_exists",
				affinity: sliceAffinity(corev1.NodeSelectorRequirement{
					Key:      gkeTPUSliceLabel,
					Operator: corev1.NodeSelectorOpExists,
				}),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pod := makeIndexedPod("missing-slice-topo", "wg", "2x2x2", "4", 0, 0)
				if tc.slice != "" {
					pod.Spec.NodeSelector[gkeTPUSliceLabel] = tc.slice
				}
				pod.Spec.Affinity = tc.affinity
				_, err := mutateWorker(t, server, pod)
				require.Error(t, err)
				assert.Contains(t, err.Error(), gkeTPUSliceLabel)
				assert.Contains(t, err.Error(), tpuSubsliceTopologyAnnotation)
				assert.Contains(t, err.Error(), tpuTopologyLabel)
			})
		}
	})

	t.Run("validateRayCluster rejects multi-host missing gke-tpu-topology with subslice annotation", func(t *testing.T) {
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
		for _, tc := range []struct {
			name         string
			nodeSelector map[string]string
			affinity     *corev1.Affinity
		}{
			{
				name: "multi-host pinned slice without gke-tpu-topology",
				nodeSelector: map[string]string{
					gkeTPUAcceleratorLabel: "tpu7x",
					gkeTPUSliceLabel:       "slice-0",
				},
			},
			{
				name:         "multi-host Exists slice without gke-tpu-topology",
				nodeSelector: map[string]string{gkeTPUAcceleratorLabel: "tpu7x"},
				affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{Key: gkeTPUSliceLabel, Operator: corev1.NodeSelectorOpExists},
								},
							}},
						},
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rc := &rayv1.RayCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "missing-topo", Namespace: "default"},
					Spec: rayv1.RayClusterSpec{
						WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
							makeWorkerGroup("wg", 2, map[string]string{
								tpuSubsliceTopologyAnnotation: "2x2x2",
							}, tc.nodeSelector, tc.affinity),
						},
					},
				}
				respRC := validateCluster(t, server, rc)
				assert.False(t, respRC.Allowed)
				assert.Contains(
					t, respRC.Result.Message,
					`must specify parent topology "cloud.google.com/gke-tpu-topology" in nodeSelector`,
				)
			})
		}
	})

	t.Run("carving 4x4x4 from named 4x4x8 slice uses static subslice discovery", func(t *testing.T) {
		supersliceNodes := make([]*corev1.Node, 0, 32)
		for i := range 32 {
			supersliceNodes = append(supersliceNodes, &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("ss-node-%02d", i),
					Labels: map[string]string{
						gkeNodePoolLabel:         fmt.Sprintf("pool-%d", i/16),
						gkeTPUAcceleratorLabel:   "tpu7x",
						tpuTopologyLabel:         "4x4x8",
						gkeTPUSliceLabel:         "superslice-0",
						gceTopologyBlockLabel:    "block-1",
						gceTopologySubblockLabel: fmt.Sprintf("subblock-%d", i/16),
						gceTopologyHostLabel:     fmt.Sprintf("ss-host-%02d", i),
					},
				},
			})
		}
		server := NewTPUWebhookServer(setupInformer(), setupNodeInformer(supersliceNodes...))

		// 4x4x4 (16 hosts) maps cleanly to gce-topology-subblock.
		rcValid := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "carve-4x4x4", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 16, map[string]string{
						tpuSubsliceTopologyAnnotation: "4x4x4",
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "4x4x8",
						gkeTPUSliceLabel:       "superslice-0",
					}, nil),
				},
			},
		}
		respValid := validateCluster(t, server, rcValid)
		assert.True(t, respValid.Allowed, "expected 4x4x4 carve to pass: %+v", respValid.Result)
		assert.Empty(t, respValid.Warnings)

		podValid := makeIndexedPod("carve-4x4x4", "wg", "4x4x8", "4", 0, 0)
		podValid.Annotations = map[string]string{tpuSubsliceTopologyAnnotation: "4x4x4"}
		podValid.Spec.NodeSelector[gkeTPUSliceLabel] = "superslice-0"
		patchedValid, err := mutateWorker(t, server, podValid)
		require.NoError(t, err)
		assertAffinityTopologyKey(t, patchedValid.Spec.Affinity, gceTopologySubblockLabel)

		// 2x2x2 (2 hosts) has no 2-host GCE topology grouping inside the 4x4x8 slice, so both
		// validation and mutation must reject rather than silently dropping affinity.
		rcAmbiguous := &rayv1.RayCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "carve-2x2x2", Namespace: "default"},
			Spec: rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					makeWorkerGroup("wg", 2, map[string]string{
						tpuSubsliceTopologyAnnotation: "2x2x2",
					}, map[string]string{
						gkeTPUAcceleratorLabel: "tpu7x",
						tpuTopologyLabel:       "4x4x8",
						gkeTPUSliceLabel:       "superslice-0",
					}, nil),
				},
			},
		}
		respAmbiguous := validateCluster(t, server, rcAmbiguous)
		assert.False(t, respAmbiguous.Allowed)
		assert.Contains(t, respAmbiguous.Result.Message, "ambiguous subslice")

		podAmbiguous := makeIndexedPod("carve-2x2x2", "wg", "4x4x8", "4", 0, 0)
		podAmbiguous.Annotations = map[string]string{tpuSubsliceTopologyAnnotation: "2x2x2"}
		podAmbiguous.Spec.NodeSelector[gkeTPUSliceLabel] = "superslice-0"
		_, err = mutateWorker(t, server, podAmbiguous)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "schedule pod for subslice on 32 possible nodes not possible")
	})

	t.Run("validateRayCluster rejects pinned slice whose labeled nodes carry another topology", func(t *testing.T) {
		sliceNode := func(name, slice, topology string) *corev1.Node {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					gkeTPUAcceleratorLabel: "tpu7x",
					tpuTopologyLabel:       topology,
					gkeTPUSliceLabel:       slice,
				},
			}}
		}
		pinned := map[string]string{
			gkeTPUAcceleratorLabel: "tpu7x",
			tpuTopologyLabel:       "2x2x4",
			gkeTPUSliceLabel:       "slice-0",
		}
		sliceIn := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: gkeTPUSliceLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"slice-0"}},
					},
				}},
			},
		}}
		for _, tc := range []struct {
			name         string
			nodes        []*corev1.Node
			nodeSelector map[string]string
			affinity     *corev1.Affinity
			wantMessage  string
		}{
			{
				name:         "labeled_nodes_all_mismatch",
				nodes:        []*corev1.Node{sliceNode("n0", "slice-0", "2x2x2"), sliceNode("n1", "slice-0", "2x2x2")},
				nodeSelector: pinned,
				wantMessage: `nodes of slice "slice-0" carry cloud.google.com/gke-tpu-topology "2x2x2", ` +
					`not the requested "2x2x4"`,
			},
			{
				name:         "labeled_nodes_match",
				nodes:        []*corev1.Node{sliceNode("n0", "slice-0", "2x2x4")},
				nodeSelector: pinned,
			},
			{
				name:         "stale_and_current_labels",
				nodes:        []*corev1.Node{sliceNode("n0", "slice-0", "2x2x2"), sliceNode("n1", "slice-0", "2x2x4")},
				nodeSelector: pinned,
			},
			{
				name:         "slice_not_labeled_yet",
				nodes:        []*corev1.Node{sliceNode("n0", "slice-1", "2x2x2")},
				nodeSelector: pinned,
			},
			{
				name:  "node_affinity_in_not_checked",
				nodes: []*corev1.Node{sliceNode("n0", "slice-0", "2x2x2")},
				nodeSelector: map[string]string{
					gkeTPUAcceleratorLabel: "tpu7x",
					tpuTopologyLabel:       "2x2x4",
				},
				affinity: sliceIn,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rc := &rayv1.RayCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "pinned-topology", Namespace: "default"},
					Spec: rayv1.RayClusterSpec{
						WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
							makeWorkerGroup("wg", 4, map[string]string{
								tpuSubsliceTopologyAnnotation: "2x2x4",
							}, tc.nodeSelector, tc.affinity),
						},
					},
				}
				server := NewTPUWebhookServer(setupInformer(), setupNodeInformer(tc.nodes...))
				resp := validateCluster(t, server, rc)
				assert.Equal(t, tc.wantMessage == "", resp.Allowed)
				assert.Equal(t, tc.wantMessage, resp.Result.Message)
			})
		}
	})
}

// repeatingJSONReader streams a synthetic JSON object `{"padding":"aaa..."}` of totalSize
// bytes without allocating the full payload in memory, while tracking total bytes read.
type repeatingJSONReader struct {
	totalSize int64
	read      atomic.Int64
}

func (r *repeatingJSONReader) Read(p []byte) (int, error) {
	pos := r.read.Load()
	if pos >= r.totalSize {
		return 0, io.EOF
	}
	const prefix = `{"padding":"`
	const suffix = `"}`
	n := 0
	for n < len(p) && pos < r.totalSize {
		switch {
		case pos < int64(len(prefix)):
			p[n] = prefix[pos]
		case pos >= r.totalSize-int64(len(suffix)):
			p[n] = suffix[pos-(r.totalSize-int64(len(suffix)))]
		default:
			p[n] = 'a'
		}
		n++
		pos++
	}
	r.read.Store(pos)
	return n, nil
}

func TestWebhookRequestBodySizeLimit(t *testing.T) {
	server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())

	// Build valid Pod and RayCluster AdmissionReview payloads.
	validPod := getTestCPUWorker("test-cluster", "cpu-group", "default")
	podAR := getTestAdmissionReview("Pod", "CREATE")
	podAR.Request.Object.Raw, _ = json.Marshal(validPod)
	validPodBody, err := json.Marshal(podAR)
	assert.NoError(t, err)

	validRC := &rayv1.RayCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "rc-test", Namespace: "default"},
	}
	rcAR := getTestAdmissionReview("RayCluster", "CREATE")
	rcAR.Request.Object.Raw, _ = json.Marshal(validRC)
	validRCBody, err := json.Marshal(rcAR)
	assert.NoError(t, err)

	endpoints := []struct {
		name      string
		path      string
		handler   http.HandlerFunc
		validBody []byte
	}{
		{
			name:      "mutate",
			path:      "/mutate",
			handler:   server.Mutate,
			validBody: validPodBody,
		},
		{
			name:      "validate",
			path:      "/validate",
			handler:   server.Validate,
			validBody: validRCBody,
		},
	}

	for _, ep := range endpoints {
		t.Run(ep.name+"/rejects oversized request with Content-Length without reading body", func(t *testing.T) {
			reader := &repeatingJSONReader{totalSize: maxRequestBodyBytes + 1}
			req := httptest.NewRequest(http.MethodPost, ep.path, reader)
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = maxRequestBodyBytes + 1
			w := httptest.NewRecorder()

			ep.handler(w, req)

			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
			assert.Equal(t, int64(0), reader.read.Load(), "should reject via Content-Length before reading body")
		})

		t.Run(ep.name+"/rejects oversized chunked stream with bounded reads", func(t *testing.T) {
			// Simulate a 100 MiB chunked JSON payload (unknown Content-Length).
			reader := &repeatingJSONReader{totalSize: 100 * 1024 * 1024}
			req := httptest.NewRequest(http.MethodPost, ep.path, io.NopCloser(reader))
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = -1
			w := httptest.NewRecorder()

			ep.handler(w, req)

			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
			assert.LessOrEqual(t, reader.read.Load(), int64(maxRequestBodyBytes+1),
				"must stop reading once maxRequestBodyBytes is exceeded")
		})

		t.Run(ep.name+"/accepts valid payload at exact maxRequestBodyBytes limit", func(t *testing.T) {
			// Pad valid JSON with leading spaces up to exactly maxRequestBodyBytes bytes.
			padLen := maxRequestBodyBytes - len(ep.validBody)
			exactBody := make([]byte, maxRequestBodyBytes)
			for i := 0; i < padLen; i++ {
				exactBody[i] = ' '
			}
			copy(exactBody[padLen:], ep.validBody)

			req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader(exactBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			ep.handler(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
		})

		t.Run(ep.name+"/rejects nil body with 400", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, ep.path, nil)
			req.Header.Set("Content-Type", "application/json")
			req.Body = nil
			w := httptest.NewRecorder()

			ep.handler(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run(ep.name+"/rejects malformed JSON with 400", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader("{invalid"))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			ep.handler(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestWebhookRequestBodySizeLimitStalledClient(t *testing.T) {
	// Use a multi-second timeout so -race has headroom to read 7 MiB before hitting the limit,
	// while a stalled handler blocked until ReadTimeout still fails promptLimit and gets EOF.
	const timeout = 5 * time.Second
	const promptLimit = 3 * time.Second

	webhook := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
	ts := httptest.NewUnstartedServer(newHTTPServer(webhook, nil).Handler)
	ts.Config.ReadTimeout = timeout
	ts.Config.WriteTimeout = timeout
	ts.Start()
	defer ts.Close()

	addr := ts.Listener.Addr().String()
	const prefix = `{"padding":"`
	oversized := make([]byte, maxRequestBodyBytes+1)
	copy(oversized, prefix)
	for i := len(prefix); i < len(oversized); i++ {
		oversized[i] = 'a'
	}

	assertPrompt413 := func(t *testing.T, writeReq func(conn net.Conn)) {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		require.NoError(t, err)
		defer conn.Close()

		require.NoError(t, conn.SetDeadline(time.Now().Add(timeout+2*time.Second)))
		writeReq(conn)
		sentAt := time.Now()

		req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/mutate", nil)
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), req)
		elapsed := time.Since(sentAt)
		require.NoError(t, err, "expected 413 response after %v", elapsed)
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)

		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		// http.ReadResponse strips Connection: close from resp.Header into resp.Close.
		assert.True(t, resp.Close, "expected Connection: close")
		assert.Less(t, elapsed, promptLimit, "expected 413 before ReadTimeout (%v), got %v", timeout, elapsed)
	}

	t.Run("stalled oversized chunked POST without terminator", func(t *testing.T) {
		assertPrompt413(t, func(conn net.Conn) {
			headers := fmt.Sprintf(
				"POST /mutate HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n",
				addr, len(oversized)+1024,
			)
			_, err := io.WriteString(conn, headers)
			require.NoError(t, err)
			_, err = conn.Write(oversized)
			require.NoError(t, err)
			// Intentionally omit the remaining chunk bytes and terminating 0\r\n\r\n.
		})
	})

	t.Run("stalled oversized Content-Length with zero body bytes", func(t *testing.T) {
		assertPrompt413(t, func(conn net.Conn) {
			headers := fmt.Sprintf(
				"POST /mutate HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
				addr, maxRequestBodyBytes+1,
			)
			_, err := io.WriteString(conn, headers)
			require.NoError(t, err)
			// Intentionally send zero body bytes.
		})
	})
}

func TestNewHTTPServerConfig(t *testing.T) {
	server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}

	srv := newHTTPServer(server, tlsCfg)

	assert.Equal(t, maxRequestHeaderBytes, srv.MaxHeaderBytes)
	assert.Equal(t, serverReadHeaderTimeout, srv.ReadHeaderTimeout)
	assert.Equal(t, serverReadTimeout, srv.ReadTimeout)
	assert.Equal(t, serverWriteTimeout, srv.WriteTimeout)
	assert.Equal(t, serverIdleTimeout, srv.IdleTimeout)
	assert.Equal(t, tlsCfg, srv.TLSConfig)

	t.Run("buildTLSConfig enforces TLS 1.2 minimum with cert-watcher", func(t *testing.T) {
		tmpDir := t.TempDir()
		origCertFile, origKeyFile := CertFile, KeyFile
		t.Cleanup(func() {
			CertFile = origCertFile
			KeyFile = origKeyFile
		})

		CertFile = filepath.Join(tmpDir, "tls.crt")
		KeyFile = filepath.Join(tmpDir, "tls.key")
		generateTestCertKeyPair(t, "Test-TLS-MinVersion", CertFile, KeyFile)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cfg, err := buildTLSConfig(ctx)
		require.NoError(t, err)
		assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
	})

	t.Run("buildTLSConfig enforces TLS 1.2 minimum with static cert flags", func(t *testing.T) {
		tmpDir := t.TempDir()
		origCertFile, origKeyFile, origServerCert, origServerKey := CertFile, KeyFile, ServerCert, ServerKey
		t.Cleanup(func() {
			CertFile = origCertFile
			KeyFile = origKeyFile
			ServerCert = origServerCert
			ServerKey = origServerKey
		})

		certFilePath := filepath.Join(tmpDir, "tls.crt")
		keyFilePath := filepath.Join(tmpDir, "tls.key")
		generateTestCertKeyPair(t, "Test-Static-TLS-MinVersion", certFilePath, keyFilePath)

		certPEM, err := os.ReadFile(certFilePath)
		assert.NoError(t, err)
		keyPEM, err := os.ReadFile(keyFilePath)
		assert.NoError(t, err)

		CertFile = ""
		KeyFile = ""
		ServerCert = base64.StdEncoding.EncodeToString(certPEM)
		ServerKey = base64.StdEncoding.EncodeToString(keyPEM)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cfg, err := buildTLSConfig(ctx)
		require.NoError(t, err)
		assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
	})
}

type failOnReadBody struct {
	reads atomic.Int64
}

func (r *failOnReadBody) Read([]byte) (int, error) {
	r.reads.Add(1)
	return 0, errors.New("unexpected body read")
}

func TestWebhookRequestMethodAndContentTypeValidation(t *testing.T) {
	validPod := getTestCPUWorker("test-cluster", "cpu-group", "default")
	podAR := getTestAdmissionReview("Pod", "CREATE")
	var err error
	podAR.Request.Object.Raw, err = json.Marshal(validPod)
	require.NoError(t, err)
	validPodBody, err := json.Marshal(podAR)
	require.NoError(t, err)

	legacyTPUPod := getTestTPUWorker("state-cluster", "tpu-group", "default", "tpu-v4-podslice", "2x2x2", "4")
	legacyPodAR := getTestAdmissionReview("Pod", "CREATE")
	legacyPodAR.Request.Namespace = "default"
	legacyPodAR.Request.Object.Raw, err = json.Marshal(legacyTPUPod)
	require.NoError(t, err)
	legacyPodBody, err := json.Marshal(legacyPodAR)
	require.NoError(t, err)

	validRC := &rayv1.RayCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "rc-test", Namespace: "default"},
	}
	rcAR := getTestAdmissionReview("RayCluster", "CREATE")
	rcAR.Request.Object.Raw, err = json.Marshal(validRC)
	require.NoError(t, err)
	validRCBody, err := json.Marshal(rcAR)
	require.NoError(t, err)

	server := NewTPUWebhookServer(setupInformer(), setupNodeInformer())
	mux := newHTTPServer(server, nil).Handler

	endpoints := []struct {
		name      string
		path      string
		handler   http.HandlerFunc
		validBody []byte
	}{
		{name: "mutate", path: "/mutate", handler: server.Mutate, validBody: validPodBody},
		{name: "validate", path: "/validate", handler: server.Validate, validBody: validRCBody},
	}

	disallowedMethods := []string{
		http.MethodGet,
		http.MethodPut,
		http.MethodDelete,
		http.MethodPatch,
		http.MethodHead,
	}

	for _, ep := range endpoints {
		for _, method := range disallowedMethods {
			t.Run(ep.name+"/rejects "+method+" before body or content-type checks", func(t *testing.T) {
				body := &failOnReadBody{}
				req := httptest.NewRequest(method, ep.path, io.NopCloser(body))
				req.Header.Set("Content-Type", "text/plain")
				req.ContentLength = maxRequestBodyBytes + 1
				w := httptest.NewRecorder()

				ep.handler(w, req)

				assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
				assert.Equal(t, http.MethodPost, w.Header().Get("Allow"))
				assert.Equal(t, int64(0), body.reads.Load())
			})

			t.Run(ep.name+"/rejects "+method+" via mux", func(t *testing.T) {
				body := &failOnReadBody{}
				req := httptest.NewRequest(method, ep.path, io.NopCloser(body))
				req.ContentLength = maxRequestBodyBytes + 1
				w := httptest.NewRecorder()

				mux.ServeHTTP(w, req)

				assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
				assert.Equal(t, http.MethodPost, w.Header().Get("Allow"))
				assert.Equal(t, int64(0), body.reads.Load())
			})
		}

		invalidContentTypes := []struct {
			name   string
			values []string
		}{
			{name: "missing"},
			{name: "empty", values: []string{""}},
			{name: "whitespace", values: []string{"   "}},
			{name: "malformed param", values: []string{"application/json; =bad"}},
			{name: "malformed trailing param", values: []string{"application/json; charset=utf-8; invalid"}},
			{name: "text/plain", values: []string{"text/plain"}},
			{name: "application/yaml", values: []string{"application/yaml"}},
			{name: "application/octet-stream", values: []string{"application/octet-stream"}},
			{name: "application/problem+json", values: []string{"application/problem+json"}},
			{name: "duplicate json and text/plain", values: []string{"application/json", "text/plain"}},
		}

		for _, tc := range invalidContentTypes {
			t.Run(ep.name+"/rejects invalid Content-Type "+tc.name+" before size limit", func(t *testing.T) {
				body := &failOnReadBody{}
				req := httptest.NewRequest(http.MethodPost, ep.path, io.NopCloser(body))
				for _, v := range tc.values {
					req.Header.Add("Content-Type", v)
				}
				req.ContentLength = maxRequestBodyBytes + 1
				w := httptest.NewRecorder()

				ep.handler(w, req)

				assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
				assert.Empty(t, w.Header().Get("Allow"))
				assert.Equal(t, int64(0), body.reads.Load())
			})
		}

		validContentTypes := []string{
			"application/json",
			"application/json; charset=utf-8",
			"Application/JSON; charset=UTF-8",
		}

		for _, ct := range validContentTypes {
			t.Run(ep.name+"/accepts valid Content-Type "+ct, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader(ep.validBody))
				req.Header.Set("Content-Type", ct)
				w := httptest.NewRecorder()

				ep.handler(w, req)
				assert.Equal(t, http.StatusOK, w.Code)

				badReq := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader("{invalid"))
				badReq.Header.Set("Content-Type", ct)
				badW := httptest.NewRecorder()
				ep.handler(badW, badReq)
				assert.Equal(t, http.StatusBadRequest, badW.Code)

				overBody := &failOnReadBody{}
				overReq := httptest.NewRequest(http.MethodPost, ep.path, io.NopCloser(overBody))
				overReq.Header.Set("Content-Type", ct)
				overReq.ContentLength = maxRequestBodyBytes + 1
				overW := httptest.NewRecorder()
				ep.handler(overW, overReq)
				assert.Equal(t, http.StatusRequestEntityTooLarge, overW.Code)
				assert.Equal(t, int64(0), overBody.reads.Load())
			})
		}
	}

	t.Run("rejected mutate requests do not mutate cacheCond state", func(t *testing.T) {
		stateServer := NewTPUWebhookServer(setupInformer(), setupNodeInformer())

		// Rejected method with valid JSON TPU Pod payload.
		req405 := httptest.NewRequest(http.MethodPut, "/mutate", bytes.NewReader(legacyPodBody))
		req405.Header.Set("Content-Type", "application/json")
		w405 := httptest.NewRecorder()
		stateServer.Mutate(w405, req405)
		assert.Equal(t, http.StatusMethodNotAllowed, w405.Code)
		assert.True(t, stateServer.cacheCond.synced)
		assert.Empty(t, stateServer.cacheCond.lastAdmitted)

		// Rejected Content-Type with valid JSON TPU Pod payload.
		req415 := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(legacyPodBody))
		req415.Header.Set("Content-Type", "text/plain")
		w415 := httptest.NewRecorder()
		stateServer.Mutate(w415, req415)
		assert.Equal(t, http.StatusUnsupportedMediaType, w415.Code)
		assert.True(t, stateServer.cacheCond.synced)
		assert.Empty(t, stateServer.cacheCond.lastAdmitted)

		// Positive control: valid POST mutates cacheCond for the same payload.
		reqOK := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(legacyPodBody))
		reqOK.Header.Set("Content-Type", "application/json")
		wOK := httptest.NewRecorder()
		stateServer.Mutate(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
		assert.False(t, stateServer.cacheCond.synced)
		assert.NotEmpty(t, stateServer.cacheCond.lastAdmitted)
	})

	t.Run("root probe endpoint continues serving GET without Content-Type", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "kuberay-tpu-webhook", w.Body.String())
	})

	t.Run("HTTP/2 rejection does not set Connection close", func(t *testing.T) {
		body := &failOnReadBody{}
		req := httptest.NewRequest(http.MethodPost, "/mutate", io.NopCloser(body))
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		req.Header.Set("Content-Type", "text/plain")
		req.ContentLength = 100
		w := httptest.NewRecorder()

		server.Mutate(w, req)

		assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
		assert.Empty(t, w.Header().Get("Connection"))
		assert.Equal(t, int64(0), body.reads.Load())
	})

	t.Run("stalled HTTP/1.1 client gets prompt 405 and 415 and prompt teardown", func(t *testing.T) {
		const timeout = 5 * time.Second
		const promptLimit = 2 * time.Second

		var mu sync.Mutex
		closedChans := make(map[string]chan struct{})
		closedChanFor := func(addr string) chan struct{} {
			mu.Lock()
			defer mu.Unlock()
			ch, ok := closedChans[addr]
			if !ok {
				ch = make(chan struct{})
				closedChans[addr] = ch
			}
			return ch
		}

		ts := httptest.NewUnstartedServer(mux)
		ts.Config.ReadTimeout = timeout
		ts.Config.WriteTimeout = timeout
		ts.Config.ConnState = func(nc net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				mu.Lock()
				ch, ok := closedChans[nc.RemoteAddr().String()]
				if !ok {
					ch = make(chan struct{})
					closedChans[nc.RemoteAddr().String()] = ch
				}
				select {
				case <-ch:
				default:
					close(ch)
				}
				mu.Unlock()
			}
		}
		ts.Start()
		t.Cleanup(ts.Close)

		addr := ts.Listener.Addr().String()
		cases := []struct {
			name        string
			method      string
			contentType string
			framing     string
			wantStatus  int
			wantAllow   string
		}{
			{
				name:        "oversized Content-Length PUT returns 405",
				method:      http.MethodPut,
				contentType: "application/json",
				framing:     fmt.Sprintf("Content-Length: %d\r\n", maxRequestBodyBytes+1),
				wantStatus:  http.StatusMethodNotAllowed,
				wantAllow:   http.MethodPost,
			},
			{
				name:        "oversized Content-Length POST text/plain returns 415",
				method:      http.MethodPost,
				contentType: "text/plain",
				framing:     fmt.Sprintf("Content-Length: %d\r\n", maxRequestBodyBytes+1),
				wantStatus:  http.StatusUnsupportedMediaType,
			},
			{
				name:        "small Content-Length PUT returns 405",
				method:      http.MethodPut,
				contentType: "application/json",
				framing:     "Content-Length: 100\r\n",
				wantStatus:  http.StatusMethodNotAllowed,
				wantAllow:   http.MethodPost,
			},
			{
				name:        "small Content-Length POST text/plain returns 415",
				method:      http.MethodPost,
				contentType: "text/plain",
				framing:     "Content-Length: 100\r\n",
				wantStatus:  http.StatusUnsupportedMediaType,
			},
			{
				name:        "chunked PUT returns 405",
				method:      http.MethodPut,
				contentType: "application/json",
				framing:     "Transfer-Encoding: chunked\r\n",
				wantStatus:  http.StatusMethodNotAllowed,
				wantAllow:   http.MethodPost,
			},
			{
				name:        "chunked POST text/plain returns 415",
				method:      http.MethodPost,
				contentType: "text/plain",
				framing:     "Transfer-Encoding: chunked\r\n",
				wantStatus:  http.StatusUnsupportedMediaType,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				conn, err := net.DialTimeout("tcp", addr, time.Second)
				require.NoError(t, err)
				defer func() { _ = conn.Close() }()
				closed := closedChanFor(conn.LocalAddr().String())
				require.NoError(t, conn.SetDeadline(time.Now().Add(timeout+time.Second)))

				headers := fmt.Sprintf(
					"%s /mutate HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\n%s\r\n",
					tc.method, addr, tc.contentType, tc.framing,
				)
				sentAt := time.Now()
				_, err = io.WriteString(conn, headers)
				require.NoError(t, err)

				br := bufio.NewReader(conn)
				req, err := http.NewRequest(tc.method, "http://"+addr+"/mutate", nil)
				require.NoError(t, err)
				resp, err := http.ReadResponse(br, req)
				respElapsed := time.Since(sentAt)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				_, _ = io.Copy(io.Discard, resp.Body)

				assert.Equal(t, tc.wantStatus, resp.StatusCode)
				assert.Equal(t, tc.wantAllow, resp.Header.Get("Allow"))
				assert.True(t, resp.Close, "expected Connection: close for unread body")
				assert.Less(t, respElapsed, promptLimit, "response stalled for %v", respElapsed)

				// Keep conn open and verify the server closes the write side and exits promptly.
				require.NoError(t, conn.SetReadDeadline(sentAt.Add(promptLimit)))
				var buf [1]byte
				n, eofErr := br.Read(buf[:])
				assert.Zero(t, n)
				assert.ErrorIs(t, eofErr, io.EOF, "expected server FIN before ReadTimeout")

				remaining := time.Until(sentAt.Add(promptLimit))
				if remaining < 0 {
					remaining = 0
				}
				select {
				case <-closed:
				case <-time.After(remaining):
					t.Errorf("server did not close connection within %v (elapsed %v)", promptLimit, time.Since(sentAt))
				}
			})
		}

		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			t.Run("bodyless HTTP/1.1 "+method+" preserves keep-alive", func(t *testing.T) {
				conn, err := net.DialTimeout("tcp", addr, time.Second)
				require.NoError(t, err)
				defer func() { _ = conn.Close() }()
				require.NoError(t, conn.SetDeadline(time.Now().Add(promptLimit)))

				br := bufio.NewReader(conn)
				rawReq := fmt.Sprintf("%s /mutate HTTP/1.1\r\nHost: %s\r\n\r\n", method, addr)
				_, err = io.WriteString(conn, rawReq)
				require.NoError(t, err)

				req, err := http.NewRequest(method, "http://"+addr+"/mutate", nil)
				require.NoError(t, err)
				resp, err := http.ReadResponse(br, req)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()

				assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
				assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))
				assert.False(t, resp.Close, "bodyless request should keep connection alive")
				assert.Empty(t, resp.Header.Get("Connection"))

				// Verify the same connection remains usable for a subsequent probe request.
				_, err = io.WriteString(conn, fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s\r\n\r\n", addr))
				require.NoError(t, err)
				probeReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
				require.NoError(t, err)
				probeResp, err := http.ReadResponse(br, probeReq)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, probeResp.Body)
				_ = probeResp.Body.Close()
				assert.Equal(t, http.StatusOK, probeResp.StatusCode)
			})
		}
	})
}
