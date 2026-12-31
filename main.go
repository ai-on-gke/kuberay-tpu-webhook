/**
 * Copyright 2024 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math"
	"mime"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	ray "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	"github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	kueuev1beta2 "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

// slice represents a TPU Pod Slice.
type slice struct {
	clusterName  string
	groupName    string
	namespace    string
	replicaIndex int
	numOfHosts   int32
}

// TPUWebhookServer is a KubeRay TPU webhook server instance.
type TPUWebhookServer struct {
	// podLister is used to query Pods from an informer cache.
	podLister listersv1.PodLister
	// nodeLister is used to query Nodes from an informer cache.
	nodeLister listersv1.NodeLister
	cacheMutex sync.Mutex
	cacheCond  *podSyncCond
}

// patch is a JSON patch describing mutate operation(s) for an incoming object.
type patch map[string]any

const (
	// TLS certificate related constants.
	certPath = "/etc/kuberay-tpu-webhook/tls/tls.crt"
	keyPath  = "/etc/kuberay-tpu-webhook/tls/tls.key"

	// TPU related constants.
	tpuProcessPortBase = 8471
	megascalePortBase  = 8081
	tpuResourceName    = corev1.ResourceName("google.com/tpu")
	tpu7xType          = "tpu7x"

	// GKE label prefix.
	gkeLabelPrefix = "cloud.google.com/"

	tpuTopologyLabel              = gkeLabelPrefix + "gke-tpu-topology"
	tpuSubsliceTopologyAnnotation = gkeLabelPrefix + "gke-tpu-slice-topology"
	legacyReplicaIndexLabelKey    = "replicaIndex"

	// GKE labels.
	gkeTPUAcceleratorLabel = gkeLabelPrefix + "gke-tpu-accelerator"
	gkeNodePoolLabel       = gkeLabelPrefix + "gke-nodepool"

	// GKE Dynamic Slicing: slice-controller sets this label to the Slice name on active Slice nodes.
	gkeTPUSliceLabel = gkeLabelPrefix + "gke-tpu-slice"

	// Topology labels.
	gceTopologyBlockLabel    = gkeLabelPrefix + "gce-topology-block"
	gceTopologySubblockLabel = gkeLabelPrefix + "gce-topology-subblock"
	gceTopologyHostLabel     = gkeLabelPrefix + "gce-topology-host"

	// Kueue and dynamic slicing annotation.
	skipTPUWebhookCheckAnnotation = gkeLabelPrefix + "skip-tpu-webhook-check"

	// GKE TPU Reference Architecture scheduler name.
	sliceSchedulerName = "slice-scheduler"

	// HTTP request/server limits and timeouts.
	// maxRequestBodyBytes matches controller-runtime's 7 MiB admission webhook limit
	// (2 x 3 MiB max Kubernetes API objects + 1 MiB AdmissionReview overhead).
	maxRequestBodyBytes     = 7 * 1024 * 1024
	maxRequestHeaderBytes   = 1 << 20 // 1 MiB
	serverReadHeaderTimeout = 10 * time.Second
	serverReadTimeout       = 30 * time.Second
	serverWriteTimeout      = 30 * time.Second
	serverIdleTimeout       = 90 * time.Second
)

// isDynamicSlicingOrKueueTASManaged returns true if the object has Kueue TAS annotations
// or explicitly requests bypassing the webhook check.
func isDynamicSlicingOrKueueTASManaged(annotations map[string]string) bool {
	if annotations != nil {
		if annotations[kueuev1beta2.PodSetRequiredTopologyAnnotation] != "" ||
			annotations[kueuev1beta2.PodSetPreferredTopologyAnnotation] != "" ||
			annotations[kueuev1beta2.PodSetUnconstrainedTopologyAnnotation] == "true" ||
			annotations[kueuev1beta2.PodSetSliceRequiredTopologyAnnotation] != "" ||
			annotations[kueuev1beta2.PodSetSliceRequiredTopologyConstraintsAnnotation] != "" ||
			annotations[skipTPUWebhookCheckAnnotation] == "true" {
			return true
		}
	}
	return false
}

// hasKueueTASSchedulingGate returns true if the Pod has the Kueue TAS scheduling gate.
func hasKueueTASSchedulingGate(pod *corev1.Pod) bool {
	for _, gate := range pod.Spec.SchedulingGates {
		if gate.Name == kueuev1beta2.TopologySchedulingGate {
			return true
		}
	}
	return false
}

// getPodTopology returns the target slice topology from the subslice annotation if set,
// falling back to the gke-tpu-topology nodeSelector.
func getPodTopology(annotations, nodeSelector map[string]string) string {
	if topology, ok := annotations[tpuSubsliceTopologyAnnotation]; ok {
		return topology
	}
	return nodeSelector[tpuTopologyLabel]
}

// requiresNodeLabel returns true if every node podSpec can schedule to must carry key, either
// via a non-empty nodeSelector entry or via In (with non-empty Values) or Exists in every required
// nodeAffinity term (terms are ORed). Explicit In/non-empty checks also guard validateRayCluster,
// which runs on the RayCluster CRD before Pod API validation.
func requiresNodeLabel(podSpec *corev1.PodSpec, key string) bool {
	if podSpec.NodeSelector[key] != "" {
		return true
	}
	if podSpec.Affinity == nil || podSpec.Affinity.NodeAffinity == nil ||
		podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for _, term := range terms {
		if !slices.ContainsFunc(term.MatchExpressions, func(e corev1.NodeSelectorRequirement) bool {
			return e.Key == key &&
				((e.Operator == corev1.NodeSelectorOpIn && len(e.Values) > 0 && !slices.Contains(e.Values, "")) ||
					e.Operator == corev1.NodeSelectorOpExists)
		}) {
			return false
		}
	}
	return len(terms) > 0
}

// targetsDynamicSlice returns true if the Pod targets whole active GKE Dynamic Slicing slices: it
// requires the slice label and sets gke-tpu-slice-topology equal to the selected gke-tpu-topology.
// Callers handle Kueue TAS, skip-tpu-webhook-check, and slice-scheduler before calling it.
func targetsDynamicSlice(annotations map[string]string, podSpec *corev1.PodSpec) bool {
	if !requiresNodeLabel(podSpec, gkeTPUSliceLabel) {
		return false
	}
	// slice-controller sets gke-tpu-topology to the Slice shape; matching it confines the Pod to
	// slices of that shape, while a different or missing value keeps static subslice handling.
	subslice := annotations[tpuSubsliceTopologyAnnotation]
	return subslice != "" && subslice == podSpec.NodeSelector[tpuTopologyLabel]
}

// validateDynamicSliceAnnotation enforces GKE's Dynamic Slicing contract for multi-host worker
// groups targeting gke-tpu-slice: pods must set gke-tpu-slice-topology so GKE injects slice
// topology environment variables.
func validateDynamicSliceAnnotation(annotations map[string]string, podSpec *corev1.PodSpec, numOfHosts int) error {
	if numOfHosts <= 1 || !requiresNodeLabel(podSpec, gkeTPUSliceLabel) {
		return nil
	}
	if annotations[tpuSubsliceTopologyAnnotation] == "" {
		return fmt.Errorf(
			"multi-host TPU worker groups targeting %q must set annotation %q matching %q "+
				"so GKE injects slice topology env vars",
			gkeTPUSliceLabel, tpuSubsliceTopologyAnnotation, tpuTopologyLabel,
		)
	}
	return nil
}

var (
	// Flag arguments.
	BindAddr       string
	KubeConfigPath string
	ServerCert     string
	ServerKey      string

	CertFile string
	KeyFile  string
)

func NewTPUWebhookServer(podLister listersv1.PodLister, nodeLister listersv1.NodeLister) *TPUWebhookServer {
	return &TPUWebhookServer{
		podLister:  podLister,
		nodeLister: nodeLister,
		cacheCond:  newPodSyncCond(),
	}
}

// rejectAdmissionRequest writes an HTTP error response for a rejected admission request.
// For HTTP/1.x requests that may carry a body (including chunked requests), it sends
// Connection: close to skip net/http's pre-flush drain and expires the read deadline so
// finishRequest's post-flush body close does not block until ReadTimeout.
func rejectAdmissionRequest(w http.ResponseWriter, r *http.Request, msg string, code int) {
	closeEarly := r.ProtoMajor == 1 && r.ContentLength != 0
	if closeEarly {
		w.Header().Set("Connection", "close")
	}
	http.Error(w, msg, code)
	if closeEarly {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	}
}

// validateAdmissionRequest ensures an incoming admission webhook request uses POST with a
// single application/json Content-Type header. On failure, it rejects the request before
// reading or wrapping r.Body and returns false.
func validateAdmissionRequest(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		rejectAdmissionRequest(w, r, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	cts := r.Header.Values("Content-Type")
	if len(cts) != 1 {
		rejectAdmissionRequest(w, r, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	mediaType, _, err := mime.ParseMediaType(cts[0])
	if err != nil || mediaType != "application/json" {
		rejectAdmissionRequest(w, r, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

// decodeAdmissionReview reads and decodes a size-bounded AdmissionReview JSON payload from r.Body.
// If decoding fails or the payload exceeds maxRequestBodyBytes, it writes the appropriate HTTP
// error response and returns false.
func decodeAdmissionReview(w http.ResponseWriter, r *http.Request) (*admissionv1.AdmissionReview, bool) {
	if r.Body == nil {
		http.Error(w, "Error decoding request body", http.StatusBadRequest)
		return nil, false
	}
	if r.ContentLength > maxRequestBodyBytes {
		klog.Warningf("Rejected oversized webhook request with Content-Length %d exceeding limit of %d bytes", r.ContentLength, maxRequestBodyBytes)
		http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}

	// Skip defer Close (blocks chunked 413 flush); keep r.Body as *http.body so net/http skips oversized unread drain.
	body := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)

	admissionReview := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(body).Decode(admissionReview); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			klog.Warningf("Rejected oversized webhook request exceeding limit of %d bytes", maxRequestBodyBytes)
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return nil, false
		}
		http.Error(w, "Error decoding request body", http.StatusBadRequest)
		return nil, false
	}
	return admissionReview, true
}

// Mutate handles http Request for Pod creation and writes a response
func (t *TPUWebhookServer) Mutate(w http.ResponseWriter, r *http.Request) {
	if !validateAdmissionRequest(w, r) {
		return
	}
	admissionReview, ok := decodeAdmissionReview(w, r)
	if !ok {
		return
	}

	if admissionReview.Request == nil || admissionReview.Request.Kind.Kind != "Pod" {
		http.Error(w, "Invalid Kind", http.StatusBadRequest)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	klog.V(0).InfoS("Mutate", "Received review for Pod creation with name", admissionReview.Request.Name)
	response, err := t.mutatePod(admissionReview)
	if err != nil {
		klog.Errorf("Failed to mutate Pod: %s", err)
		http.Error(w, "Failed to mutate Pod", http.StatusForbidden)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	admissionReview.Response = response
	responseBytes, err := json.Marshal(admissionReview)
	if err != nil {
		klog.Errorf("Failed to encode response: %s", err)
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, string(responseBytes))
}

// Validate handles http Request for RayCluster creation and writes a response
func (t *TPUWebhookServer) Validate(w http.ResponseWriter, r *http.Request) {
	if !validateAdmissionRequest(w, r) {
		return
	}
	admissionReview, ok := decodeAdmissionReview(w, r)
	if !ok {
		return
	}

	if admissionReview.Request == nil || admissionReview.Request.Kind.Kind != "RayCluster" {
		http.Error(w, "Invalid Kind", http.StatusBadRequest)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	klog.V(0).InfoS("Validate", "Received review for RayCluster creation with name", admissionReview.Request.Name)
	response, err := t.validateRayCluster(admissionReview)
	if err != nil {
		klog.Errorf("Failed to validate RayCluster: %s", err)
		http.Error(w, "Failed to validate RayCluster", http.StatusForbidden)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	admissionReview.Response = response
	responseBytes, err := json.Marshal(admissionReview)
	if err != nil {
		klog.Errorf("Failed to encode response: %s", err)
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, string(responseBytes))
}

// printsliceToTPUHosts logs sliceToTPUHosts contents for debugging
func printsliceToTPUHosts(sliceToTPUHosts map[slice][]int) {
	for slice, workerList := range sliceToTPUHosts {
		klog.V(1).InfoS("printsliceToTPUHosts", "RayCluster", slice.namespace+"/"+slice.clusterName, "Worker Group", slice.groupName)
		for _, workerID := range workerList {
			klog.V(1).InfoS("printsliceToTPUHosts", "RayCluster", slice.namespace+"/"+slice.clusterName, "Worker ID", workerID)
		}
	}
}

// containerRequestingTPUs returns whether containers are requesting TPU resources
func containerRequestingTPUs(containers ...corev1.Container) bool {
	for _, container := range containers {
		if l := container.Resources.Limits; l != nil {
			if resource := l[tpuResourceName]; !resource.IsZero() {
				return true
			}
		}
		if r := container.Resources.Requests; r != nil {
			if resource := r[tpuResourceName]; !resource.IsZero() {
				return true
			}
		}
	}
	return false
}

// getNumTPUChipsRequested returns the total `google.com/TPU` Resource request value
// summed across all containers. This indicates the total number of TPU chips the Pod requires.
func getNumTPUChipsRequested(containers ...corev1.Container) int64 {
	totalTPUs := int64(0)
	for _, container := range containers {
		containerTPU := int64(0)
		hasRequest := false

		if r := container.Resources.Requests; r != nil {
			if resource := r[tpuResourceName]; !resource.IsZero() {
				containerTPU = resource.Value()
				hasRequest = true
			}
		}
		if !hasRequest {
			// default to limit if request is omitted
			if l := container.Resources.Limits; l != nil {
				if resource := l[tpuResourceName]; !resource.IsZero() {
					containerTPU = resource.Value()
				}
			}
		}
		totalTPUs += containerTPU
	}
	return totalTPUs
}

// getNumTPUHostsFromTopology returns number of TPU VM hosts in Pod Slice specified by gke-tpu-topology Pod nodeSelector
func getNumTPUHostsFromTopology(clusterName string, groupName string, namespace string, topology string, chipsPerHost int64) (int32, error) {
	if topology == "" {
		return 0, errors.New("TPU topology not specified")
	}
	topologyDims, err := getDimsFromTopology(topology)
	if err != nil {
		klog.ErrorS(err, "getNumTPUHostsFromTopology", "RayCluster", namespace+"/"+clusterName, "Worker Group", groupName, "gke-tpu-topology", topology)
		return 0, err
	}
	chips := calculateTotalChips(topologyDims)
	// calculate the # of VMs using # of chips per host
	hosts := max(int32(chips)/int32(chipsPerHost), 1)
	klog.V(1).InfoS("getNumTPUHostsFromTopology", "RayCluster", namespace+"/"+clusterName, "Worker Group", groupName, "topology", topology, "chips", chips, "hosts", hosts)
	return hosts, nil
}

// getDimsFromTopology returns the dimensions of the TPU topology as a slice of int64.
// It normalizes 2D topologies to 3D by adding a 3rd dimension of 1.
func getDimsFromTopology(topology string) ([]int, error) {
	var topologyDims []int
	topologyDimStrs := strings.Split(topology, "x")
	for _, s := range topologyDimStrs {
		n, err := strconv.Atoi(s)
		if err != nil {
			return nil, err
		}
		topologyDims = append(topologyDims, n)
	}

	// Add 3rd dimension of 1 to 2D topologies (e.g. 2x2 -> 2x2x1).
	if len(topologyDims) == 2 {
		topologyDims = append(topologyDims, 1)
	}
	return topologyDims, nil
}

// calculateTotalChips returns the total number of chips in the topology.
func calculateTotalChips(topologyDims []int) int {
	totalChips := 1
	for _, chips := range topologyDims {
		totalChips *= int(chips)
	}
	return totalChips
}

// extractRayCluster returns RayCluster unmarshalled from an admission request
func extractRayCluster(admissionReview *admissionv1.AdmissionReview) (*ray.RayCluster, error) {
	if admissionReview.Request.Kind.Kind != "RayCluster" {
		return nil, fmt.Errorf("Expected RayCluster but got %s", admissionReview.Request.Kind.Kind)
	}

	rayCluster := ray.RayCluster{}
	if err := json.Unmarshal(admissionReview.Request.Object.Raw, &rayCluster); err != nil {
		return nil, err
	}

	return &rayCluster, nil
}

// generateHeadlessServiceName returns the expected TPU headless service name for a RayCluster
func generateHeadlessServiceName(clusterName string) string {
	serviceName := fmt.Sprintf("%s-%s", clusterName, utils.HeadlessServiceSuffix)

	// Apply the same truncation as in the RayCluster controller when generating the headless service
	// name. This is to maintain the up-to 63 char compatibility guarantee for hostnames (RFC 1123).
	return utils.CheckName(serviceName)
}

// genDNSHostnames returns list of DNS hostnames for TPU VM hosts as a string
func genDNSHostnames(numOfHosts int32, groupName string, clusterName string, namespace string, replicaIndex int) (string, error) {
	if numOfHosts == 0 {
		err := errors.New("workerGroupSpec NumOfHosts not set")
		return "", err
	}
	headlessServiceName := generateHeadlessServiceName(clusterName)
	hostNames := make([]string, numOfHosts)
	// Host names will be of the form {WORKER_GROUP_NAME}-{REPLICA_INDEX}-{HOST_INDEX}.{CLUSTER_NAME}-headless
	for j := 0; j < int(numOfHosts); j++ {
		hostNames[j] = fmt.Sprintf("%s-%d-%d.%s", groupName, replicaIndex, j, headlessServiceName)
	}
	klog.V(1).InfoS("genDNSHostnames", "RayCluster", namespace+"/"+clusterName, "NumOfHosts", numOfHosts, "Replica Index", replicaIndex)
	return strings.Join(hostNames, ","), nil
}

// getTPUProcessAddresses returns the list of process addresses (host:port) for all containers in the slice.
// The base port is 8476. TPU_PROCESS_ADDRESSES replaces TPU_WORKER_HOSTNAMES for Ironwood (v7x) TPUs and newer.
func getTPUProcessAddresses(numOfHosts int32, numTpuContainers int, groupName, clusterName string, replicaIndex int) (string, error) {
	if numOfHosts == 0 {
		return "", errors.New("workerGroupSpec NumOfHosts not set")
	}
	headlessServiceName := generateHeadlessServiceName(clusterName)
	var addresses []string

	for h := 0; h < int(numOfHosts); h++ {
		hostName := fmt.Sprintf("%s-%d-%d.%s", groupName, replicaIndex, h, headlessServiceName)
		for c := 0; c < numTpuContainers; c++ {
			port := tpuProcessPortBase + c
			addresses = append(addresses, fmt.Sprintf("%s:%d", hostName, port))
		}
	}
	return strings.Join(addresses, ","), nil
}

// injectHostnames TPU_WORKER_HOSTNAMES into a Pod for multi-host initialization.
func injectHostnames(clusterName string, hostNames string, envPath string, container corev1.Container, patches *[]patch, envArrayExists bool) bool {
	tpuWorkerHostNames := corev1.EnvVar{
		Name:  "TPU_WORKER_HOSTNAMES",
		Value: hostNames,
	}
	_, envIdx, _ := getEnvironmentVariable("TPU_WORKER_HOSTNAMES", container)
	*patches, envArrayExists = setEnvVarPatch(*patches, tpuWorkerHostNames, envPath, envIdx, envArrayExists)

	return envArrayExists
}

// injectTorchTpuEnvsIfNeeded injects Torch TPU environment variables into a Pod if not already set.
func injectTorchTpuEnvsIfNeeded(hostnames string, topology string, container corev1.Container, envPath string, patches *[]patch, envArrayExists bool, tpuSupportTensorNode bool) (bool, error) {
	if _, _, exists := getEnvironmentVariable("TORCH_TPU_TOPOLOGY", container); exists {
		return envArrayExists, nil
	}

	topologyDims, err := getDimsFromTopology(topology)
	if err != nil {
		return envArrayExists, err
	}

	var topologyStrParts []string
	for _, dim := range topologyDims {
		topologyStrParts = append(topologyStrParts, strconv.Itoa(dim))
	}

	// Build TORCH_TPU_TOPOLOGY
	topologyStr := strings.Join(topologyStrParts, ",")
	if tpuSupportTensorNode {
		// TensorNode TPUs have multi-chiplet (2 per physical chip) architecture
		topologyStr += ",2"
	}

	klog.V(1).InfoS("injectTorchTpuEnvs", "Injecting TORCH_TPU_TOPOLOGY", topologyStr)
	envArrayExists = injectTorchTPUTopology(topologyStr, envPath, patches, envArrayExists)

	// Build TORCH_TPU_SLICEBUILDER_ADDRESSES
	hostnamesList := strings.Split(hostnames, ",")
	chipsPerHost := calculateTotalChips(topologyDims) / len(hostnamesList)

	if tpuSupportTensorNode {
		// TensorNode TPUs have multi-chiplet (2 per physical chip) architecture
		chipsPerHost *= 2
	}

	var addresses []string
	for _, host := range hostnamesList {
		for i := 0; i < chipsPerHost; i++ {
			addresses = append(addresses, fmt.Sprintf("%s:%d", host, tpuProcessPortBase+i))
		}
	}

	addressesStr := strings.Join(addresses, ",")
	klog.V(1).InfoS("injectTorchTpuEnvs", "Injecting TORCH_TPU_SLICEBUILDER_ADDRESSES", addressesStr)
	envArrayExists = injectTorchTPUSlicebuilderAddresses(addressesStr, envPath, patches, envArrayExists)

	return envArrayExists, nil
}

// injectTorchTPUTopology injects TORCH_TPU_TOPOLOGY into a Pod.
func injectTorchTPUTopology(topologyStr string, envPath string, patches *[]patch, envArrayExists bool) bool {
	torchTpuTopology := corev1.EnvVar{
		Name:  "TORCH_TPU_TOPOLOGY",
		Value: topologyStr,
	}
	*patches, envArrayExists = addEnvVarPatch(*patches, torchTpuTopology, envPath, envArrayExists)

	return envArrayExists
}

// injectTorchTPUSlicebuilderAddresses injects TORCH_TPU_SLICEBUILDER_ADDRESSES into a Pod.
func injectTorchTPUSlicebuilderAddresses(addresses string, envPath string, patches *[]patch, envArrayExists bool) bool {
	torchTpuSlicebuilderAddresses := corev1.EnvVar{
		Name:  "TORCH_TPU_SLICEBUILDER_ADDRESSES",
		Value: addresses,
	}
	*patches, envArrayExists = addEnvVarPatch(*patches, torchTpuSlicebuilderAddresses, envPath, envArrayExists)
	return envArrayExists
}

// injectSubdomain sets the Pod subdomain to match the headless service.
func injectSubdomain(clusterName string, patches *[]patch) {
	subdomainPatch := patch{
		"op":    "add",
		"path":  "/spec/subdomain",
		"value": generateHeadlessServiceName(clusterName),
	}
	*patches = append(*patches, subdomainPatch)
}

// injectReplicaLabel injects replicaIndex label into a Pod for TPU Pod scheduling and Ray multi-host autoscaling
func injectReplicaLabel(clusterName string, namespace string, replicaIndex int, workerGroupName string, patches *[]patch) {
	labelPatch := patch{"op": "add"}
	labelPath := "/metadata/labels/replicaIndex"
	replicaLabelValue := fmt.Sprintf("%s-%d", workerGroupName, replicaIndex)

	klog.V(1).InfoS("injectReplicaLabel", "RayCluster", namespace+"/"+clusterName, legacyReplicaIndexLabelKey, replicaLabelValue)

	labelPatch["path"] = labelPath
	labelPatch["value"] = replicaLabelValue

	*patches = append(*patches, labelPatch)
}

// makeLabelSelectorRequirement is a helper function to create a LabelSelectorRequirement
// with a given key, operator, and values.
func makeLabelSelectorRequirement(key string, op metav1.LabelSelectorOperator, values ...string) metav1.LabelSelectorRequirement {
	return metav1.LabelSelectorRequirement{
		Key:      key,
		Operator: op,
		Values:   values,
	}
}

// getGKETopologyKey returns the first GKE topology key found in the Pod's required podAffinity
// (with explicit=true), defaulting to the nodepool key (with explicit=false) if none are found.
func getGKETopologyKey(pod *corev1.Pod) (string, bool) {
	// Use explicit user-configured podAffinity if present.
	if pod.Spec.Affinity != nil && pod.Spec.Affinity.PodAffinity != nil {
		for _, term := range pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
			if strings.HasPrefix(term.TopologyKey, gkeLabelPrefix) {
				return term.TopologyKey, true
			}
		}
	}

	// Use GKE label mapping one pod set to a node pool by default.
	return gkeNodePoolLabel, false
}

// injectAffinity injects pod affinity and anti-affinity scheduling constraints using replicaIndex and cluster labels
// to ensure TPU Pods from the same multi-host replica are co-located.
func (t *TPUWebhookServer) injectAffinity(pod *corev1.Pod, replicaIndex int, numOfHosts int, workerGroupName string, patches *[]patch) error {
	// Skip affinity and anti-affinity injection if the pod is managed by Kueue TAS (with or without
	// Dynamic Slicing), skip-tpu-webhook-check, or slice-scheduler. Those controllers handle
	// placement and assign exact hostnames, so injecting synthetic affinity interferes with them.
	if isDynamicSlicingOrKueueTASManaged(pod.Annotations) || hasKueueTASSchedulingGate(pod) || pod.Spec.SchedulerName == sliceSchedulerName {
		return nil
	}
	if err := validateDynamicSliceAnnotation(pod.Annotations, &pod.Spec, numOfHosts); err != nil {
		return err
	}

	clusterName := pod.Labels[utils.RayClusterLabelKey]
	topologyKey, explicit := getGKETopologyKey(pod)
	dynamicSlice := targetsDynamicSlice(pod.Annotations, &pod.Spec)
	if dynamicSlice && !explicit {
		// A node pool can hold several slices and a slice can span node pools, so scope to the slice.
		topologyKey = gkeTPUSliceLabel
	}

	// Discover a more specific GCE topology key (host/subblock/block, or nodepool if unambiguous)
	// when carving a subslice and not targeting a whole Dynamic Slicing Slice CR.
	if _, subsliceRequested := pod.Annotations[tpuSubsliceTopologyAnnotation]; subsliceRequested && !dynamicSlice {
		selector := labels.SelectorFromSet(pod.Spec.NodeSelector)
		nodes, err := t.nodeLister.List(selector)
		if err == nil && len(nodes) > 0 {
			topology := buildTPUTopology(nodes)
			if key, err := topology.subsliceAffinityKey(numOfHosts); err == nil {
				topologyKey = key
			} else {
				// If no topologyKey could be identified despite nodes being
				// available, the pod should be rejected with an error.
				return fmt.Errorf("schedule pod for subslice on %d possible nodes not possible: %w", len(nodes), err)
			}
		} else if err != nil {
			klog.V(0).ErrorS(err, "Cannot choose subslice affinity key, list nodes returned err")
			return err
		} else if len(nodes) == 0 {
			klog.V(0).Info("Cannot choose subslice affinity key, no nodes exist for choose subslice affinity")
			// This is not an error because the pod may need to be admitted to
			// trigger scale up.
			// It will almost certainly be scheduled incorrectly, but the
			// RayCluster admission should have already warned the user.
		}
	}

	var affinityLabelKey string
	var affinityLabelValue string

	// Check if the Pod has native KubeRay indexing labels
	replicaName, hasReplicaNameLabel := pod.Labels[utils.RayWorkerReplicaNameKey]
	_, hasHostLabel := pod.Labels[utils.RayHostIndexKey]

	// Determine the label to use for affinity, set either by KubeRay or this webhook.
	if hasReplicaNameLabel && hasHostLabel {
		// Use the unique replica name (e.g. ray.io/worker-group-replica-name: workergroup-xh3hf) for scheduling constraints
		affinityLabelKey = utils.RayWorkerReplicaNameKey
		affinityLabelValue = replicaName
	} else {
		// Fallback to legacy webhook label (e.g. replicaIndex: workergroup-0)
		affinityLabelKey = legacyReplicaIndexLabelKey
		affinityLabelValue = fmt.Sprintf("%s-%d", workerGroupName, replicaIndex)
	}

	// Co-schedule Pods with the same unique replica name and RayCluster in one topologyKey domain.
	replicaIn := makeLabelSelectorRequirement(affinityLabelKey, metav1.LabelSelectorOpIn, affinityLabelValue)
	clusterIn := makeLabelSelectorRequirement(utils.RayClusterLabelKey, metav1.LabelSelectorOpIn, clusterName)
	podAffinityTerm := corev1.PodAffinityTerm{
		LabelSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{replicaIn, clusterIn},
		},
		TopologyKey: topologyKey,
	}

	// Avoid sharing a topologyKey domain with Pods of a different replica name label.
	replicaNotIn := makeLabelSelectorRequirement(affinityLabelKey, metav1.LabelSelectorOpNotIn, affinityLabelValue)
	clusterNotIn := makeLabelSelectorRequirement(utils.RayClusterLabelKey, metav1.LabelSelectorOpNotIn, clusterName)
	replicaExists := makeLabelSelectorRequirement(affinityLabelKey, metav1.LabelSelectorOpExists)

	podAntiAffinityTerms := []corev1.PodAffinityTerm{
		{
			// Repel pods in the same cluster that have a different replica index.
			LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					replicaNotIn,
					clusterIn,
				},
			},
			TopologyKey: topologyKey,
		},
		{
			// Repel Pods from different RayClusters from this topologyKey domain.
			LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					clusterNotIn,
					replicaExists,
				},
			},
			TopologyKey: topologyKey,
			NamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "kubernetes.io/metadata.name",
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"kube-system"}, // match all except kube-system
					},
				},
			},
		},
	}

	// Incorporate existing affinity if present.
	combinedAffinity := corev1.Affinity{}
	if pod.Spec.Affinity != nil {
		combinedAffinity = *pod.Spec.Affinity.DeepCopy()
	}

	if combinedAffinity.PodAffinity == nil {
		combinedAffinity.PodAffinity = &corev1.PodAffinity{}
	}
	combinedAffinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
		combinedAffinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
		podAffinityTerm,
	)

	if combinedAffinity.PodAntiAffinity == nil {
		combinedAffinity.PodAntiAffinity = &corev1.PodAntiAffinity{}
	}
	combinedAffinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
		combinedAffinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
		podAntiAffinityTerms...,
	)

	*patches = append(*patches, patch{
		"op":    "add",
		"path":  "/spec/affinity",
		"value": combinedAffinity,
	})
	return nil
}

// checkWorkersMatchTopology returns whether the # of Ray TPU worker pods equals the # of hosts defined in the topology key
func checkWorkersMatchTopology(clusterName string, namespace string, workerGroupSpec ray.WorkerGroupSpec) (bool, error) {
	klog.V(1).InfoS("checkWorkersMatchTopology", "RayCluster", namespace+"/"+clusterName, "workerGroup", workerGroupSpec.GroupName)
	numHosts := workerGroupSpec.NumOfHosts // 1 TPU VM host -> 1 Ray worker pod
	if numHosts == 0 {
		return false, errors.New("workerGroupSpec NumOfHosts not set")
	}
	groupName := workerGroupSpec.GroupName
	containers := workerGroupSpec.Template.Spec.Containers
	if len(containers) == 0 {
		return false, errors.New("Container path not specified")
	}
	if containerRequestingTPUs(containers...) {
		topology := getPodTopology(workerGroupSpec.Template.Annotations, workerGroupSpec.Template.Spec.NodeSelector)
		klog.V(0).InfoS("checkWorkersMatchTopology", "RayCluster", namespace+"/"+clusterName, "topology", topology, "NumOfHosts", numHosts)
		if topology == "" {
			err := errors.New("TPU topology not specified")
			klog.ErrorS(err, "checkWorkersMatchTopology", "RayCluster", namespace+"/"+clusterName, "topology", topology)
			return false, err
		}
		chipsPerHost := getNumTPUChipsRequested(containers...)
		if chipsPerHost == 0 {
			err := errors.New("Container does not set TPU limits")
			klog.ErrorS(err, "checkWorkersMatchTopology", "RayCluster", namespace+"/"+clusterName, "topology", topology)
			return false, err
		}
		expectedHosts, err := getNumTPUHostsFromTopology(clusterName, groupName, namespace, topology, chipsPerHost)
		if err != nil {
			return false, err
		}

		if expectedHosts != numHosts {
			return false, nil
		}
	}
	return true, nil
}

// validateRayCluster returns an Admission Response after checking Ray worker groups match TPU scheduling constraints
func (t *TPUWebhookServer) validateRayCluster(admissionReview *admissionv1.AdmissionReview) (*admissionv1.AdmissionResponse, error) {
	raycluster, err := extractRayCluster(admissionReview)
	if err != nil {
		return nil, err
	}

	admit := true
	status := "Success"
	message := ""
	var warnings []string
	clusterName := raycluster.Name
	if clusterName == "" {
		clusterName = admissionReview.Request.Name
	}
	namespace := raycluster.Namespace
	klog.V(1).InfoS("validateRayCluster", "RayCluster", namespace+"/"+clusterName)
	workerGroupSpecs := raycluster.Spec.WorkerGroupSpecs
	for i := 0; i < len(workerGroupSpecs); i++ {
		workerGroupSpec := workerGroupSpecs[i]
		workerGroupContainers := workerGroupSpec.Template.Spec.Containers
		if len(workerGroupContainers) != 0 && !containerRequestingTPUs(workerGroupContainers...) {
			// pass through if no TPUs are requested
			continue
		}
		// validate NumOfHosts for worker group matches topology nodeSelector
		workersMatchTopology, err := checkWorkersMatchTopology(clusterName, namespace, workerGroupSpec)
		if err != nil {
			return nil, err
		}

		if !workersMatchTopology {
			admit = false
			status = "Failure"
			message = "Number of workers in worker group not equal to specified topology"
			break
		}

		// Skip placement and subslice checks when the Pod template is managed by Kueue TAS,
		// skip-tpu-webhook-check, or slice-scheduler.
		annotations := workerGroupSpec.Template.Annotations
		podSpec := &workerGroupSpec.Template.Spec
		if isDynamicSlicingOrKueueTASManaged(annotations) || podSpec.SchedulerName == sliceSchedulerName {
			continue
		}

		// KubeRay does not copy RayCluster annotations to Pods, so cluster-level bypasses skip only
		// the subslice check below; injectAffinity enforces this one on every worker Pod.
		if err := validateDynamicSliceAnnotation(annotations, podSpec, int(workerGroupSpec.NumOfHosts)); err != nil {
			admit = false
			status = "Failure"
			message = err.Error()
			break
		}
		if isDynamicSlicingOrKueueTASManaged(raycluster.Annotations) {
			continue
		}

		admitErr, err := t.checkPinnedSliceTopology(podSpec.NodeSelector)
		if err != nil {
			return nil, err
		}
		if admitErr != nil {
			admit = false
			status = "Failure"
			message = admitErr.Error()
			break
		}

		// If sub-slicing is requested and not targeting a whole Dynamic Slicing slice, ensure we
		// can find a satisfying static topology key.
		desiredSubslice, subsliceRequested := annotations[tpuSubsliceTopologyAnnotation]
		if subsliceRequested && !targetsDynamicSlice(annotations, podSpec) {
			warning, admitErr, err := t.checkSubsliceAffinity(workerGroupSpec, desiredSubslice)
			if err != nil {
				return nil, err
			}
			if admitErr != nil {
				admit = false
				status = "Failure"
				message = admitErr.Error()
				break
			}
			if len(warning) > 0 {
				warnings = append(warnings, warning)
			}
		}
	}

	// Create AdmissionResponse
	admissionResponse := &admissionv1.AdmissionResponse{
		UID:     admissionReview.Request.UID,
		Allowed: admit,
		Result: &metav1.Status{
			Status:  status,
			Message: message,
		},
		Warnings: warnings,
	}
	return admissionResponse, nil
}

func (t *TPUWebhookServer) checkSubsliceAffinity(workerGroupSpec ray.WorkerGroupSpec, desiredSubslice string) (warning string, admitErr, err error) {
	numHosts := int(workerGroupSpec.NumOfHosts)
	if numHosts <= 1 {
		// Single-host workers can run anywhere.
		return "", nil, nil
	}

	parentTopology := workerGroupSpec.Template.Spec.NodeSelector[tpuTopologyLabel]
	if parentTopology == "" {
		return "", fmt.Errorf("must specify parent topology %q in nodeSelector when using subslice annotation", tpuTopologyLabel), nil
	}

	if !sliceIsSubset(parentTopology, desiredSubslice) {
		return "", fmt.Errorf("subslice %q is not smaller than parent %q", desiredSubslice, parentTopology), nil
	}

	selector := labels.SelectorFromSet(workerGroupSpec.Template.Spec.NodeSelector)
	nodes, err := t.nodeLister.List(selector)
	if err != nil {
		return "", nil, err
	}

	if len(nodes) == 0 {
		warning := fmt.Sprintf("Subsliced TPU worker group %q targets zero nodes (cannot discover subslice affinity) and will need to be re-created after nodes are provisioned.", workerGroupSpec.GroupName)
		return warning, nil, nil
	}

	tpuType := workerGroupSpec.Template.Spec.NodeSelector[gkeTPUAcceleratorLabel]
	topology := buildTPUTopology(nodes)
	if topology.missingTopologyInfo() {
		return "", fmt.Errorf("cannot subslice TPU type %q without Dynamic Slicing (https://docs.cloud.google.com/kubernetes-engine/docs/concepts/dynamic-slicing)", tpuType), nil
	}
	topology.prettyPrint()
	topologyKey, err := topology.subsliceAffinityKey(numHosts)
	if err != nil {
		return "", fmt.Errorf("ambiguous subslice: %w", err), nil
	}

	// The mapping of TPU type, slice, and subslice should always
	// result in the same topologyKey. Log this mapping for
	// debuggability.
	klog.V(0).Infof("subslice (type=%q, parent=%q, slice=%q) -> %q", tpuType, parentTopology, desiredSubslice, topologyKey)

	return "", nil, nil
}

// checkPinnedSliceTopology returns an admission error when nodeSelector pins a Slice whose
// labeled nodes all carry a different gke-tpu-topology, because default-scheduler can never
// place such a worker group. slice-controller sets both labels in one node patch after the
// Slice becomes ACTIVE, so a Slice without labeled nodes is still forming and is not checked.
func (t *TPUWebhookServer) checkPinnedSliceTopology(nodeSelector map[string]string) (admitErr, err error) {
	sliceName, topology := nodeSelector[gkeTPUSliceLabel], nodeSelector[tpuTopologyLabel]
	if sliceName == "" || topology == "" {
		return nil, nil
	}
	nodes, err := t.nodeLister.List(labels.SelectorFromSet(labels.Set{gkeTPUSliceLabel: sliceName}))
	if err != nil {
		return nil, err
	}
	matches := func(n *corev1.Node) bool { return n.Labels[tpuTopologyLabel] == topology }
	if len(nodes) == 0 || slices.ContainsFunc(nodes, matches) {
		return nil, nil
	}
	return fmt.Errorf("nodes of slice %q carry %s %q, not the requested %q",
		sliceName, tpuTopologyLabel, nodes[0].Labels[tpuTopologyLabel], topology), nil
}

// sliceIsSubset returns true if the parent slice is dimensionally at least as
// big as the child, i.e. the child square or cube fits within the parent.
func sliceIsSubset(parent, child string) bool {
	parentDims := strings.Split(parent, "x")
	childDims := strings.Split(child, "x")
	if len(parentDims) != len(childDims) {
		return false
	}
	for i := range len(parentDims) {
		parentVal, err1 := strconv.Atoi(parentDims[i])
		childVal, err2 := strconv.Atoi(childDims[i])
		if err1 != nil || err2 != nil {
			return false
		}
		if childVal > parentVal {
			return false
		}
	}
	return true
}

// getEnvironmentVariable returns value associated with a given Container environment variable,
// its index in container.Env, and whether it exists
func getEnvironmentVariable(varName string, container corev1.Container) (string, int, bool) {
	if container.Env != nil && len(container.Env) > 0 {
		for i := len(container.Env) - 1; i >= 0; i-- {
			if container.Env[i].Name == varName {
				return container.Env[i].Value, i, true
			}
		}
	}
	return "", -1, false
}

// getReplicaIndex returns the next lowest-index Pod Slice (worker group replica) to assign a Pod to in the RayCluster
// there are three possible cases here:
//  1. sliceToTPUHosts is empty, this is the first pod the webhook intercepts
//     - assign this pod to replica 0
//  2. The Pod Slice exists in sliceToTPUHosts, but has # created workers < NumOfHosts
//     - assign this pod to the lowest index replica with # created workers < NumOfHosts
//     pods to the same replica
//  3. sliceToTPUHosts isn't empty, but all slices have # workers == NumOfHosts
//     - this occurs when the pod we intercept is the first pod of a different slice in the cluster
//     - we keep track of how many replicas of the same worker group have been added to sliceToTPUHosts
//     so far, and assign this pod to the next integer replicaIndex
func getReplicaIndex(sliceToTPUHosts map[slice][]int, clusterName string, groupName string, namespace string) int {
	// first pod created in cluster
	if len(sliceToTPUHosts) == 0 {
		return 0
	}
	nextLowestId := math.MaxInt32
	existingIndices := make(map[int]bool, len(sliceToTPUHosts))
	for slice, workerList := range sliceToTPUHosts {
		if slice.clusterName == clusterName && slice.groupName == groupName && slice.namespace == namespace {
			existingIndices[slice.replicaIndex] = true
			createdPods := len(workerList)
			if createdPods < int(slice.numOfHosts) {
				if slice.replicaIndex < nextLowestId {
					nextLowestId = slice.replicaIndex
				}
			}
		}
	}
	// If no ID was found, this is the first pod of a new slice in the cluster,
	// which should either be added to the end (one plus the last observed
	// slice) or slot into an existing gap (e.g. a previous slice was
	// preempted).
	if nextLowestId == math.MaxInt32 {
		// By the pigeonhole principle, there must be at least one missing
		// replica index in the range [0, len(existingIndices)].
		for i := range len(existingIndices) + 1 {
			if !existingIndices[i] {
				nextLowestId = i
				break
			}
		}
	}
	klog.V(1).InfoS("getReplicaIndex", "RayCluster", namespace+"/"+clusterName, "Worker Group", groupName, "Replica Index", nextLowestId)
	return nextLowestId
}

// getNextWorkerID returns the next lowest TPU_WORKER_ID in the Pod Slice
func getNextWorkerID(sliceToTPUHosts map[slice][]int, podSlice slice, namespace string, replicaIndex int) (int, error) {
	tpuWorkerID := 0 // defaults to 0 (first Pod in slice)
	if len(sliceToTPUHosts) == 0 || len(sliceToTPUHosts[podSlice]) == 0 {
		return tpuWorkerID, nil
	}
	sort.Ints(sliceToTPUHosts[podSlice])
	// iterate through existing workers and get the next lowest, unused ID
	lastID := 0
	for index, workerID := range sliceToTPUHosts[podSlice] {
		// check for incorrect assignment of IDs
		if index == 0 {
			lastID = workerID
		} else if workerID == lastID {
			return 0, errors.New("Identical TPU_WORKER_ID assigned to multiple TPU workers in slice")
		}
		// get the next lowest, valid TPU_WORKER_ID
		if workerID != tpuWorkerID {
			break
		}
		lastID = workerID
		tpuWorkerID++
	}
	klog.V(1).InfoS("getNextWorkerID", "RayCluster", namespace+"/"+podSlice.clusterName, "Worker Group", podSlice.groupName, legacyReplicaIndexLabelKey, replicaIndex, "TPU_WORKER_ID", tpuWorkerID)
	return tpuWorkerID, nil
}

// getSliceToTPUHosts returns a mapping representing the current RayCluster state of TPU pods using a PodLister
func (t *TPUWebhookServer) getSliceToTPUHosts(clusterName string, groupName string, namespace string, numOfHosts int32) (map[slice][]int, error) {
	sliceToTPUHosts := make(map[slice][]int)

	// we only care about workers in the same RayCluster and worker group when assigning IDs
	podsInGroup, err := t.podLister.Pods(namespace).List(labels.SelectorFromSet(labels.Set{utils.RayClusterLabelKey: clusterName, utils.RayNodeGroupLabelKey: groupName}))
	if err != nil {
		return nil, err
	}

	if podsInGroup == nil {
		// return an empty mapping if no Pods with 'ray.io/group' label found
		return sliceToTPUHosts, nil
	}
	klog.V(1).InfoS("getSliceToTPUHosts", "RayCluster", namespace+"/"+clusterName, "# Pods in Group", len(podsInGroup))
	for _, existingPod := range podsInGroup {
		if existingPod.DeletionTimestamp != nil {
			continue
		}
		existingNamespace := existingPod.Namespace
		// check that Pods are in the same namespace
		if namespace != existingNamespace {
			continue
		}

		if !containerRequestingTPUs(existingPod.Spec.Containers...) {
			// Pod does not request TPUs, 'ray.io/group' is not a TPU worker group
			return sliceToTPUHosts, nil
		}
		replicaIndexLabel := existingPod.Labels[legacyReplicaIndexLabelKey]
		if replicaIndexLabel == "" {
			// Pod has not been intercepted by the KubeRay TPU webhook yet
			continue
		}
		replicaIndexLabelValues := strings.Split(replicaIndexLabel, "-")
		existingReplicaIndex, _ := strconv.Atoi(replicaIndexLabelValues[len(replicaIndexLabelValues)-1])

		// Number of containers in this Pod to index.
		numTpuContainers := 0
		for _, c := range existingPod.Spec.Containers {
			if containerRequestingTPUs(c) {
				numTpuContainers++
			}
		}

		podSlice := slice{clusterName, groupName, namespace, existingReplicaIndex, numOfHosts}
		hostIndex := -1
		for _, container := range existingPod.Spec.Containers {
			if !containerRequestingTPUs(container) {
				continue
			}

			tpuWorkerIDEnvVar, _, _ := getEnvironmentVariable("TPU_WORKER_ID", container)
			if tpuWorkerIDEnvVar == "" {
				// If the container has been admitted without a TPU_WORKER_ID, return
				// an error as this will cause the TPU slice to fail JAX initialization.
				return nil, errors.New("existing TPU worker missing TPU_WORKER_ID")
			}
			foundWorkerID, err := strconv.Atoi(tpuWorkerIDEnvVar)
			if err != nil {
				klog.ErrorS(err, "getSliceToTPUHosts", "RayCluster", namespace+"/"+clusterName, "TPU_WORKER_ID", tpuWorkerIDEnvVar)
				continue
			}
			// Determine the host this worker is running on.
			hostIndex = foundWorkerID / numTpuContainers
			break
		}
		if hostIndex != -1 {
			if sliceToTPUHosts[podSlice] == nil {
				sliceToTPUHosts[podSlice] = []int{hostIndex}
			} else {
				sliceToTPUHosts[podSlice] = append(sliceToTPUHosts[podSlice], hostIndex)
			}
			klog.V(1).InfoS("getSliceToTPUHosts", "RayCluster", namespace+"/"+clusterName, legacyReplicaIndexLabelKey, existingReplicaIndex, "HostIndex", hostIndex)
		}
	}
	return sliceToTPUHosts, nil
}

// extractPod returns a Pod unmarshalled from an Admission Request
func extractPod(admissionReview *admissionv1.AdmissionReview) (*corev1.Pod, error) {
	if admissionReview.Request.Kind.Kind != "Pod" {
		return nil, fmt.Errorf("Expected Pod but got %s", admissionReview.Request.Kind.Kind)
	}

	pod := corev1.Pod{}
	if admissionReview.Request.Operation == "CREATE" {
		if err := json.Unmarshal(admissionReview.Request.Object.Raw, &pod); err != nil {
			return nil, err
		}
	}

	return &pod, nil
}

// addEnvVarPatch is a helper to create a JSON patch to add an environment variable to a container.
// It returns the updated patch slice and a boolean indicating that the env array now exists.
func addEnvVarPatch(patches []patch, envVar corev1.EnvVar, path string, envArrayExists bool) ([]patch, bool) {
	p := patch{"op": "add"}
	if envArrayExists {
		// Env array exists, append to it.
		p["path"] = fmt.Sprintf("%s/-", path)
		p["value"] = envVar
	} else {
		// Env array doesn't exist, create it.
		p["path"] = path
		p["value"] = []corev1.EnvVar{envVar}
	}
	patches = append(patches, p)

	return patches, true
}

// replaceEnvVarPatch is a helper to create a JSON patch to replace an existing environment variable in a container.
func replaceEnvVarPatch(patches []patch, envVar corev1.EnvVar, path string, envIdx int) []patch {
	p := patch{
		"op":    "replace",
		"path":  fmt.Sprintf("%s/%d", path, envIdx),
		"value": envVar,
	}
	return append(patches, p)
}

// setEnvVarPatch creates a JSON patch to replace an existing environment variable if envIdx >= 0,
// or add it to the container if envIdx < 0.
func setEnvVarPatch(patches []patch, envVar corev1.EnvVar, path string, envIdx int, envArrayExists bool) ([]patch, bool) {
	if envIdx >= 0 {
		return replaceEnvVarPatch(patches, envVar, path, envIdx), true
	}
	return addEnvVarPatch(patches, envVar, path, envArrayExists)
}

// mutatePod returns an Admission Response after injecting TPU related fields to a given Pod
func (t *TPUWebhookServer) mutatePod(admissionReview *admissionv1.AdmissionReview) (*admissionv1.AdmissionResponse, error) {
	pod, err := extractPod(admissionReview)
	if err != nil {
		return nil, err
	}

	var patches []patch
	admissionResponse := &admissionv1.AdmissionResponse{
		UID:     admissionReview.Request.UID,
		Allowed: true,
	}

	containers := pod.Spec.Containers
	if containers == nil {
		return nil, errors.New("Container path not specified")
	}
	if !containerRequestingTPUs(containers...) {
		// if no TPUs are requested, simply admit the Pod
		return admissionResponse, nil
	}

	// ray operator only sets GenerateName field - doesn't include random suffix until after admission request
	// use mapping of {cluster name, group name, replicaIndex} -> workers to extract next TPU_WORKER_ID
	clusterName := pod.Labels[utils.RayClusterLabelKey]
	if clusterName == "" {
		return nil, errors.New("Ray Pod created by KubeRay missing RayCluster label")
	}
	groupName := pod.Labels[utils.RayNodeGroupLabelKey]
	if groupName == "" {
		return nil, errors.New("Ray Pod created by KubeRay missing Group label")
	}
	namespace := pod.Namespace
	topology := getPodTopology(pod.Annotations, pod.Spec.NodeSelector)
	if topology == "" {
		return nil, errors.New("Ray Pod created by KubeRay missing TPU topology nodeSelector")
	}
	// assign worker to the next unique ID in the Pod Slice and update map
	chipsPerHost := getNumTPUChipsRequested(containers...)
	numOfHosts, _ := getNumTPUHostsFromTopology(clusterName, groupName, namespace, topology, chipsPerHost) // ignore error here because topology may not be set yet

	// Detect v7x TPU accelerator
	isV7x := false
	if selector, ok := pod.Spec.NodeSelector[gkeTPUAcceleratorLabel]; ok && strings.HasPrefix(selector, tpu7xType) {
		isV7x = true
	}

	// v7x (Ironwood) TPUs can run multiple NUMA-aligned containers per Pod to optimize
	// memory bandwidth across the dual-chiplet architecture. We count them to assign
	// unique worker IDs and network ports to each independent ML process.
	numTpuContainers := 0
	for _, c := range containers {
		if containerRequestingTPUs(c) {
			numTpuContainers++
		}
	}

	// Pod indexing variables from K8s labels or assigned dynamically.
	var replicaIndex int
	var tpuWorkerID int

	replicaIndexStr, hasReplicaLabel := pod.Labels[utils.RayWorkerReplicaIndexKey]
	hostIndexStr, hasHostLabel := pod.Labels[utils.RayHostIndexKey]

	if hasReplicaLabel && (hasHostLabel || numOfHosts <= 1) {
		// In KubeRay v1.5, Pod indexing is performed by RayCluster controller when RayMultiHostIndexing
		// feature is enabled. For single-host workers (numOfHosts <= 1), KubeRay sets
		// ray.io/worker-group-replica-index and omits ray.io/replica-host-index.
		klog.V(1).InfoS("mutatePod", "Found Ray indexing labels for KubeRay Pod", pod.Name)

		var err error
		replicaIndex, err = strconv.Atoi(replicaIndexStr)
		if err != nil {
			return nil, fmt.Errorf("failed to parse replica index label: %w", err)
		}

		if hasHostLabel {
			tpuWorkerID, err = strconv.Atoi(hostIndexStr)
			if err != nil {
				return nil, fmt.Errorf("failed to parse host index label: %w", err)
			}
		}
	} else {
		// Fallback for older KubeRay versions that do not set K8s index labels.
		replicaIndex, tpuWorkerID, err = t.legacyAssignIndices(pod, clusterName, groupName, namespace, numOfHosts, &patches)
		if err != nil {
			return nil, err
		}
	}

	headlessServiceName := generateHeadlessServiceName(clusterName)

	if numOfHosts > 1 {
		// inject hostname and subdomain into pod spec for DNS records
		hostname := fmt.Sprintf("%s-%d-%d", groupName, replicaIndex, tpuWorkerID)
		klog.V(1).InfoS("mutatePod", "RayCluster", namespace+"/"+clusterName, "hostname", hostname)
		hostnamePatch := patch{"op": "add", "path": "/spec/hostname", "value": hostname}
		patches = append(patches, hostnamePatch)

		injectSubdomain(clusterName, &patches)

		// inject pod affinity/anti-affinity for scheduling.
		if err := t.injectAffinity(pod, replicaIndex, int(numOfHosts), groupName, &patches); err != nil {
			return nil, err
		}
	}

	// inject all environment variables into the container requesting TPUs
	tpuContainerIndex := 0
	for i := 0; i < len(containers); i++ {
		container := containers[i]
		if containerRequestingTPUs(container) {
			path := fmt.Sprintf("/spec/containers/%d/env", i)
			isEnvInitialized := len(container.Env) > 0

			// For TPU generations up until v6e, TPU_WORKER_ID was indexed per TPU Pod.
			// With Ironwood TPU and newer, worker IDs are unique per container requesting TPU.
			finalWorkerID := tpuWorkerID
			if isV7x {
				finalWorkerID = (tpuWorkerID * numTpuContainers) + tpuContainerIndex
			}

			// Multi-Slice variable injection logic.
			if _, _, exists := getEnvironmentVariable("MEGASCALE_NUM_SLICES", container); exists {
				// Set MEGASCALE_SLICE_ID, the index of this replica within the worker group.
				// Multiple TPU multi-host replicas in the same worker group are assumed to be apart
				// of a multi-slice configuration.
				if val, envIdx, _ := getEnvironmentVariable("MEGASCALE_SLICE_ID", container); val == "" {
					patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{
						Name:  "MEGASCALE_SLICE_ID",
						Value: fmt.Sprint(replicaIndex),
					}, path, envIdx, isEnvInitialized)
				}

				// Set MEGASCALE_COORDINATOR_ADDRESS, the address of worker 0 of slice 0.
				if val, envIdx, _ := getEnvironmentVariable("MEGASCALE_COORDINATOR_ADDRESS", container); val == "" {
					coordAddress := fmt.Sprintf("%s-0-0.%s", groupName, headlessServiceName)
					if isV7x {
						// Target container 0's port
						coordAddress = fmt.Sprintf("%s:%d", coordAddress, megascalePortBase)
					}
					patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{
						Name:  "MEGASCALE_COORDINATOR_ADDRESS",
						Value: coordAddress,
					}, path, envIdx, isEnvInitialized)
				}

				// Set MEGASCALE_PORT, defaulting to 8081 since 8080 is used by Ray for metrics.
				megascalePort := fmt.Sprint(megascalePortBase)
				if isV7x {
					megascalePort = fmt.Sprint(megascalePortBase + tpuContainerIndex)
				}
				if val, envIdx, _ := getEnvironmentVariable("MEGASCALE_PORT", container); val == "" {
					patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{
						Name:  "MEGASCALE_PORT",
						Value: megascalePort,
					}, path, envIdx, isEnvInitialized)
				}
			}

			hostnames := "localhost"
			if numOfHosts > 1 {
				// Legacy: inject TPU_WORKER_HOSTNAMES
				hostnames, _, _ = getEnvironmentVariable("TPU_WORKER_HOSTNAMES", container)
				if hostnames == "" || hostnames == "localhost" {
					// Inject value if unset or set to default value.
					hostnames, err = genDNSHostnames(numOfHosts, groupName, clusterName, namespace, replicaIndex)
					if err != nil {
						return nil, err
					}
					klog.V(1).InfoS("mutatePod", "RayCluster", namespace+"/"+clusterName, "TPU_WORKER_HOSTNAMES", hostnames)
					isEnvInitialized = injectHostnames(clusterName, hostnames, path, container, &patches, isEnvInitialized)
				}

				if isV7x {
					// v7x only: Inject TPU_PROCESS_ADDRESSES & TPU_PROCESS_PORT
					val, envIdx, _ := getEnvironmentVariable("TPU_PROCESS_ADDRESSES", container)
					if val == "" || strings.Contains(val, "localhost") {
						// Inject value if unset or set to default value.
						processAddresses, err := getTPUProcessAddresses(numOfHosts, numTpuContainers, groupName, clusterName, replicaIndex)
						if err != nil {
							return nil, err
						}
						klog.V(1).InfoS("mutatePod v7x", "RayCluster", namespace+"/"+clusterName, "TPU_PROCESS_ADDRESSES", processAddresses)
						patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{Name: "TPU_PROCESS_ADDRESSES", Value: processAddresses}, path, envIdx, isEnvInitialized)
					}

					if val, envIdx, _ := getEnvironmentVariable("TPU_PROCESS_PORT", container); val == "" {
						patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{Name: "TPU_PROCESS_PORT", Value: fmt.Sprint(tpuProcessPortBase + tpuContainerIndex)}, path, envIdx, isEnvInitialized)
					}
				}
			}

			// Network addressing injection logic.
			isEnvInitialized, err = injectTorchTpuEnvsIfNeeded(hostnames, topology, container, path, &patches, isEnvInitialized, isV7x)
			if err != nil {
				return nil, err
			}

			// inject TPU_WORKER_ID
			valWorkerID, envIdx, _ := getEnvironmentVariable("TPU_WORKER_ID", container)
			expectedID := fmt.Sprint(finalWorkerID)
			isDefault := valWorkerID == "0" || valWorkerID == fmt.Sprint(tpuContainerIndex)

			if valWorkerID == "" || (isDefault && valWorkerID != expectedID) {
				// Overwrite ID if unset, or if set to default erroneously in a multi-host or multi-container env.
				klog.V(1).InfoS("mutatePod", "RayCluster", namespace+"/"+clusterName, "TPU_WORKER_ID", finalWorkerID, "Replica Index", replicaIndex)
				workerID := corev1.EnvVar{
					Name:  "TPU_WORKER_ID",
					Value: fmt.Sprint(finalWorkerID),
				}
				patches, isEnvInitialized = setEnvVarPatch(patches, workerID, path, envIdx, isEnvInitialized)
			}
			// inject TPU_NAME
			if value, envIdx, _ := getEnvironmentVariable("TPU_NAME", container); value == "" {
				tpuNameValue := fmt.Sprintf("%s-%d", groupName, replicaIndex)
				klog.V(1).InfoS("mutatePod", "RayCluster", namespace+"/"+clusterName, "TPU_NAME", tpuNameValue, "Replica Index", replicaIndex)
				patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{
					Name:  "TPU_NAME",
					Value: tpuNameValue,
				}, path, envIdx, isEnvInitialized)
			}

			// inject TPU_DEVICE_PLUGIN_HOST_IP. This Env Var is required for TPU_DEVICE_PLUGIN_ADDR
			if _, _, exists := getEnvironmentVariable("TPU_DEVICE_PLUGIN_HOST_IP", container); !exists {
				klog.V(1).InfoS("mutatePod, add TPU_DEVICE_PLUGIN_HOST_IP", "RayCluster", namespace+"/"+clusterName)
				tpuDevicePluginAddr := corev1.EnvVar{
					Name: "TPU_DEVICE_PLUGIN_HOST_IP",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{
							FieldPath: "status.hostIP",
						},
					},
				}
				patches, isEnvInitialized = addEnvVarPatch(patches, tpuDevicePluginAddr, path, isEnvInitialized)
			}

			// inject TPU_DEVICE_PLUGIN_ADDR
			if value, envIdx, _ := getEnvironmentVariable("TPU_DEVICE_PLUGIN_ADDR", container); value == "" {
				tpuDevicePluginAddrValue := "$(TPU_DEVICE_PLUGIN_HOST_IP):2112"
				klog.V(1).InfoS("mutatePod", "RayCluster", namespace+"/"+clusterName, "TPU_DEVICE_PLUGIN_ADDR", tpuDevicePluginAddrValue)
				patches, isEnvInitialized = setEnvVarPatch(patches, corev1.EnvVar{
					Name:  "TPU_DEVICE_PLUGIN_ADDR",
					Value: tpuDevicePluginAddrValue,
				}, path, envIdx, isEnvInitialized)
			}
			tpuContainerIndex++
		}
	}

	patchBytes, err := json.Marshal(patches)
	if err != nil {
		return nil, err
	}

	admissionResponse.Patch = patchBytes
	admissionResponse.PatchType = func() *admissionv1.PatchType {
		pt := admissionv1.PatchTypeJSONPatch
		return &pt
	}()
	return admissionResponse, nil
}

// legacyAssignIndices assigns replicaIndex and tpuWorkerID for older KubeRay versions.
func (t *TPUWebhookServer) legacyAssignIndices(pod *corev1.Pod, clusterName, groupName, namespace string, numOfHosts int32, patches *[]patch) (int, int, error) {
	t.cacheMutex.Lock()
	defer t.cacheMutex.Unlock()

	// Wait for PodInformer cache to update from previous requests.
	timedOut := t.cacheCond.Wait(1 * time.Second)
	if timedOut {
		klog.V(0).Infof("Mutating pod %s with a stale cache", pod.GetName())
	}

	// Query k8s client to populate sliceToTPUHosts.
	sliceToTPUHosts, err := t.getSliceToTPUHosts(clusterName, groupName, namespace, numOfHosts)
	if err != nil {
		return 0, 0, err
	}

	replicaIndex := getReplicaIndex(sliceToTPUHosts, clusterName, groupName, namespace)
	podSlice := slice{clusterName, groupName, namespace, replicaIndex, numOfHosts}
	tpuWorkerID, err := getNextWorkerID(sliceToTPUHosts, podSlice, namespace, replicaIndex)
	if err != nil {
		return 0, 0, err
	}

	// Update state for next request.
	t.cacheCond.Admit(fmt.Sprintf("%s-%s-%s-%d-%d", namespace, clusterName, groupName, replicaIndex, tpuWorkerID))

	// Manually inject the replicaIndex label
	injectReplicaLabel(clusterName, namespace, replicaIndex, groupName, patches)

	return replicaIndex, tpuWorkerID, nil
}

// buildTLSConfig builds a TLS config for the webhook server.
// It supports two modes:
//  1. Using cert-watcher with a context and file paths specified by CertFile and KeyFile flags.
//  2. Using static certificates, either from the ServerCert and ServerKey base64-encoded flags,
//     or by reading directly from the default certPath and keyPath.
func buildTLSConfig(ctx context.Context) (*tls.Config, error) {
	if CertFile != "" && KeyFile != "" {
		klog.Infof("Using cert-watcher for TLS. CertFile: %s, KeyFile: %s", CertFile, KeyFile)
		cw, err := certwatcher.New(CertFile, KeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize cert watcher: %w", err)
		}

		go func() {
			klog.V(1).Info("Starting certificate watcher...")
			if err := cw.Start(ctx); err != nil {
				klog.Errorf("certificate watcher error: %v", err)
			}
		}()

		return &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: cw.GetCertificate,
		}, nil
	}

	var certPEM, keyPEM []byte
	var err error

	if ServerCert != "" && ServerKey != "" {
		klog.Infof("Using base64-encoded flags for TLS.")
		certPEM, err = base64.StdEncoding.DecodeString(ServerCert)
		if err != nil {
			return nil, fmt.Errorf("failed to decode server cert: %w", err)
		}
		keyPEM, err = base64.StdEncoding.DecodeString(ServerKey)
		if err != nil {
			return nil, fmt.Errorf("failed to decode server key: %w", err)
		}
	} else {
		klog.Infof("Using certificate files for TLS. CertPath: %s, KeyPath: %s", certPath, keyPath)
		certPEM, err = os.ReadFile(certPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read server cert file %s: %w", certPath, err)
		}
		keyPEM, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read server key file %s: %w", keyPath, err)
		}
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to create x509 key pair: %w", err)
	}

	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}, nil
}

func init() {
	flag.StringVar(&BindAddr, "bind-address", ":443", "Address to bind HTTPS service to")
	flag.StringVar(&KubeConfigPath, "kube-config-path", "", "Kubernetes config path for k8s client")
	flag.StringVar(&ServerCert, "server-cert", "", "base64-encoded server certificate for TLS")
	flag.StringVar(&ServerKey, "server-key", "", "base64-encoded server key for TLS")
	flag.StringVar(&CertFile, "tls-cert-file", "", "File containing the x509 Certificate for HTTPS")
	flag.StringVar(&KeyFile, "tls-private-key-file", "", "File containing the x509 private key matching --tls-cert-file.")

	// set klog verbosity level
	klog.InitFlags(nil)
}

// addPod allows next goroutine to start once the webhook PodInformer cache updates
func (t *TPUWebhookServer) addPod(obj interface{}) {
	pod := obj.(*corev1.Pod)
	klog.V(1).InfoS("addPod", "Pod", pod.Namespace+"/"+pod.Name, "Time", time.Now())
	if _, err := t.isLastAdmittedPod(pod); err != nil {
		klog.V(0).ErrorS(err, "Failed to verify local cache from pod informer update", "name", pod.GetName())
	}
}

func (t *TPUWebhookServer) isLastAdmittedPod(pod *corev1.Pod) (bool, error) {
	if pod.Spec.Containers == nil || !containerRequestingTPUs(pod.Spec.Containers...) {
		// Pod does not use TPUs.
		return false, nil
	}
	replicaIndex := pod.Labels[legacyReplicaIndexLabelKey]
	if replicaIndex == "" {
		// Pod was not mutated by the webhook.
		return false, nil
	}
	clusterName := pod.Labels[utils.RayClusterLabelKey]
	if clusterName == "" {
		return false, errors.New("Ray Pod created by KubeRay missing RayCluster label")
	}
	namespace := pod.Namespace
	numTpuContainers := 0
	for _, container := range pod.Spec.Containers {
		if containerRequestingTPUs(container) {
			numTpuContainers++
		}
	}
	for _, container := range pod.Spec.Containers {
		if !containerRequestingTPUs(container) {
			// Skip to the next container.
			continue
		}
		tpuWorkerID, _, _ := getEnvironmentVariable("TPU_WORKER_ID", container)
		if tpuWorkerID == "" {
			// TPU pod container was not intercepted by the webhook.
			continue
		}
		workerID, err := strconv.Atoi(tpuWorkerID)
		if err != nil {
			return false, fmt.Errorf("failed to parse TPU_WORKER_ID: %w", err)
		}

		// Inform the cache control mechanism of the host index that legacyAssignIndices
		// admitted. Container 0 of a v7x multi-container Pod holds hostIndex*numTpuContainers,
		// mirroring getSliceToTPUHosts.
		hostIndex := workerID / numTpuContainers
		uniquePodID := fmt.Sprintf("%s-%s-%s-%d", namespace, clusterName, replicaIndex, hostIndex)
		return t.cacheCond.Signal(uniquePodID), nil
	}
	return false, nil
}

// podSyncCond provides a synchronization primitive that allows the mutating
// webhook to unblock one in-flight request at a time when the informer cache is
// ready.
type podSyncCond struct {
	m            sync.Mutex
	wakeChan     chan struct{}
	synced       bool
	lastAdmitted string
}

func newPodSyncCond() *podSyncCond {
	c := &podSyncCond{
		wakeChan: make(chan struct{}, 1),
		synced:   true,
	}
	return c
}

// Wait blocks until the cache is up-to-date or the timeout is reached.
// up-to-date.
func (c *podSyncCond) Wait(timeout time.Duration) (timedout bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	// The lock must be held while reading or writing c.synced, but cannot be
	// held while blocking on the channel or timer.
	c.m.Lock()
	defer c.m.Unlock()

	for !c.synced { // Lock is held while reading state.
		c.m.Unlock() // Release lock while waiting to be unblocked.
		select {
		case <-c.wakeChan:
			c.m.Lock()
			continue // Try checking t.synced again with lock held.
		case <-timer.C:
			// If cache does not sync within the timeout, assume the
			// lastAdmitted pod will never appear. Release the cache sync bit
			// and return.
			c.m.Lock()
			klog.V(0).Infof("Timed out waiting for pod %q to be added to cache", c.lastAdmitted)
			c.synced = true
			return true
		}
	}

	// Drain wakeChan of any pre-buffered events that were waiting before Wait
	// was called.
drain:
	for {
		select {
		case <-c.wakeChan:
		default:
			break drain
		}
	}
	return false
}

// Admit invalidates the cache and blocks Lock until the admitted pod has synced
// to the cache.
func (c *podSyncCond) Admit(pod string) {
	c.m.Lock()
	defer c.m.Unlock()
	c.synced = false
	c.lastAdmitted = pod
}

// Signal marks a pod as received in the cache. The lock does not need to be
// held. Returns true if the cache is marked synced as a result.
func (c *podSyncCond) Signal(pod string) bool {
	c.m.Lock()
	defer c.m.Unlock()
	// If the pod received by the informer matches the one we last admitted --
	// and were waiting for -- then we can mark the cache as synced and wake one
	// in-flight request.
	if pod == c.lastAdmitted {
		c.synced = true
		c.lastAdmitted = ""

		// Wake by sending to wakeChan. Select with an empty default allows us
		// to skip if there is no blocked request.
		select {
		case c.wakeChan <- struct{}{}:
		default:
		}

		return true
	}
	return false
}

// TPUTopology indexes the statically discoverable topology labels for TPU
// nodes.
type TPUTopology struct {
	Hosts     map[string][]*corev1.Node
	Subblocks map[string][]*corev1.Node
	Blocks    map[string][]*corev1.Node
	NodePools map[string][]*corev1.Node
}

func buildTPUTopology(nodes []*corev1.Node) *TPUTopology {
	t := &TPUTopology{
		Hosts:     make(map[string][]*corev1.Node),
		Subblocks: make(map[string][]*corev1.Node),
		Blocks:    make(map[string][]*corev1.Node),
		NodePools: make(map[string][]*corev1.Node),
	}
	for _, node := range nodes {
		var (
			pool     = node.Labels[gkeNodePoolLabel]
			block    = node.Labels[gceTopologyBlockLabel]
			subblock = node.Labels[gceTopologySubblockLabel]
			host     = node.Labels[gceTopologyHostLabel]
		)

		if pool != "" {
			t.NodePools[pool] = append(t.NodePools[pool], node)
		}
		if block != "" {
			t.Blocks[block] = append(t.Blocks[block], node)
		}
		if subblock != "" {
			t.Subblocks[subblock] = append(t.Subblocks[subblock], node)
		}
		if host != "" {
			t.Hosts[host] = append(t.Hosts[host], node)
		}
	}
	return t
}

// missingTopologyInfo returns true if the topology struct has nodes in a
// nodepool, but none can be indexed by GCE topology label.
func (t *TPUTopology) missingTopologyInfo() bool {
	return len(t.NodePools) > 0 && len(t.Hosts) == 0 && len(t.Subblocks) == 0 && len(t.Blocks) == 0
}

// prettyPrint logs the sizes of the node label select-able TPU groups.
func (t *TPUTopology) prettyPrint() {
	klog.V(0).Info("TPU Topology:")
	klog.V(0).Infof("  Host      has %d groups of sizes %v", len(t.Hosts), sliceLengths(t.Hosts))
	klog.V(0).Infof("  Subblocks has %d groups of sizes %v", len(t.Subblocks), sliceLengths(t.Subblocks))
	klog.V(0).Infof("  Blocks    has %d groups of sizes %v", len(t.Blocks), sliceLengths(t.Blocks))
	klog.V(0).Infof("  NodePools has %d groups of sizes %v", len(t.NodePools), sliceLengths(t.NodePools))
}

func sliceLengths[K comparable, T any](m map[K][]T) []int {
	lens := make(map[int]struct{})
	for _, s := range m {
		lens[len(s)] = struct{}{}
	}
	return slices.Collect(maps.Keys(lens))
}

// subsliceAffinityKey looks up which node label (if any) selects a set of nodes
// of size numHosts.
func (t *TPUTopology) subsliceAffinityKey(numHosts int) (string, error) {
	for name, nodes := range t.Hosts {
		if len(nodes) == numHosts {
			klog.V(0).Infof("%d workers can use TPU host %q", numHosts, name)
			return gceTopologyHostLabel, nil
		}
	}
	for name, nodes := range t.Subblocks {
		if len(nodes) == numHosts {
			klog.V(0).Infof("%d workers can use TPU subblock %q", numHosts, name)
			return gceTopologySubblockLabel, nil
		}
	}
	for name, nodes := range t.Blocks {
		if len(nodes) == numHosts {
			klog.V(0).Infof("%d workers can use TPU block %q", numHosts, name)
			return gceTopologyBlockLabel, nil
		}
	}
	for name, nodes := range t.NodePools {
		if len(nodes) == numHosts {
			klog.V(0).Infof("%d workers can use entire nodepool %q", numHosts, name)
			return gkeNodePoolLabel, nil
		}
	}
	return "", fmt.Errorf("could not find affinity rule to schedule %d hosts", numHosts)
}

// newHTTPServer builds the webhook's HTTP server with handlers, limits, and timeouts.
func newHTTPServer(tpuWebhookServer *TPUWebhookServer, tlsConfig *tls.Config) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "kuberay-tpu-webhook")
	})
	mux.HandleFunc("/mutate", tpuWebhookServer.Mutate)
	mux.HandleFunc("/validate", tpuWebhookServer.Validate)

	return &http.Server{
		Addr:              BindAddr,
		Handler:           mux,
		TLSConfig:         tlsConfig,
		MaxHeaderBytes:    maxRequestHeaderBytes,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		WriteTimeout:      serverWriteTimeout,
		IdleTimeout:       serverIdleTimeout,
	}
}

// startServer sets up and runs the webhook's HTTP server.
func startServer(tpuWebhookServer *TPUWebhookServer) error {
	klog.V(0).Info("Starting KubeRay TPU webhook server...")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tlsConfig, err := buildTLSConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to build TLS config: %w", err)
	}

	srv := newHTTPServer(tpuWebhookServer, tlsConfig)

	klog.Infof("HTTPS server listening on %s", BindAddr)
	return srv.ListenAndServeTLS("", "")
}

func main() {
	flag.Parse()

	// Validate that only one set of cert flags are  used together.
	serverCertFlagsSet := ServerCert != "" || ServerKey != ""
	certFileFlagsSet := CertFile != "" || KeyFile != ""
	if serverCertFlagsSet && certFileFlagsSet {
		klog.Fatal("Configuration error: both TLS base64 and path flags defined at the same time.")
	}

	// use in-cluster config if kubeConfig path is not passed as a flag
	var client *kubernetes.Clientset
	if KubeConfigPath == "" {
		config, err := rest.InClusterConfig()
		if err != nil {
			panic(err)
		}
		client = kubernetes.NewForConfigOrDie(config)
	} else {
		config, err := clientcmd.BuildConfigFromFlags("", KubeConfigPath)
		if err != nil {
			panic(err)
		}
		client = kubernetes.NewForConfigOrDie(config)
	}

	// instantiate PodInformer for Ray worker pods in the GKE cluster
	tweakListOptionsFunc := func(options *metav1.ListOptions) {
		options.LabelSelector = "ray.io/node-type=worker,app.kubernetes.io/created-by=kuberay-operator"
	}
	factory := informers.NewFilteredSharedInformerFactory(client, 1*time.Minute, metav1.NamespaceAll, tweakListOptionsFunc)
	podInformer := factory.Core().V1().Pods().Informer()

	// instantiate NodeInformer for TPU nodes in the GKE cluster
	tweakNodeListOptionsFunc := func(options *metav1.ListOptions) {
		options.LabelSelector = gkeTPUAcceleratorLabel
	}
	nodeFactory := informers.NewFilteredSharedInformerFactory(client, 1*time.Minute, metav1.NamespaceAll, tweakNodeListOptionsFunc)
	nodeInformer := nodeFactory.Core().V1().Nodes().Informer()

	// start the Informers and wait for cache sync
	stopCh := make(chan struct{})
	factory.Start(stopCh)
	nodeFactory.Start(stopCh)
	factory.WaitForCacheSync(stopCh)
	nodeFactory.WaitForCacheSync(stopCh)

	if !cache.WaitForCacheSync(stopCh, podInformer.HasSynced) {
		klog.Fatal("Timed out waiting for PodInformer to sync")
	}
	if !cache.WaitForCacheSync(stopCh, nodeInformer.HasSynced) {
		klog.Fatal("Timed out waiting for NodeInformer to sync")
	}

	podLister := factory.Core().V1().Pods().Lister()
	nodeLister := nodeFactory.Core().V1().Nodes().Lister()

	if podLister == nil {
		klog.Fatal("Failed to initialize Pod Lister")
	}
	if nodeLister == nil {
		klog.Fatal("Failed to initialize Node Lister")
	}

	// close the informers on exit
	defer close(stopCh)

	tpuWebhookServer := NewTPUWebhookServer(podLister, nodeLister)

	// Add custom event handler for Pod creation
	podInformer.AddEventHandler(
		cache.ResourceEventHandlerFuncs{
			AddFunc: tpuWebhookServer.addPod,
		},
	)

	// Start the webhook server.
	if err := startServer(tpuWebhookServer); err != nil && !errors.Is(err, http.ErrServerClosed) {
		klog.Fatalf("Failed to start server: %v", err)
	}
	klog.V(0).Info("Server closed")
}
