package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/api/admission/v1beta1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes"
	rest "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

// Circuit Breaker States
type CircuitState int

const (
	StateClosed CircuitState = iota
	StateOpen
	StateHalfOpen
)

// CircuitBreaker for placeholder deletion
type CircuitBreaker struct {
	mu               sync.RWMutex
	state            CircuitState
	failureCount     int
	successCount     int
	lastFailureTime  time.Time
	failureThreshold int
	successThreshold int
	timeout          time.Duration
}

type ServerParameters struct {
	port     int    // webhook server port
	certFile string // path to the x509 certificate for https
	keyFile  string // path to the x509 private key matching `CertFile`
}

type patchOperation struct {
	Op    string      `json:"op"`
	Path  string      `json:"path"`
	Value interface{} `json:"value,omitempty"`
}

var parameters ServerParameters
var (
	universalDeserializer = serializer.NewCodecFactory(runtime.NewScheme()).UniversalDeserializer()
)
var config *rest.Config
var clientSet *kubernetes.Clientset
var circuitBreaker *CircuitBreaker

func main() {
	useKubeConfig := os.Getenv("USE_KUBECONFIG")
	kubeConfigFilePath := os.Getenv("KUBECONFIG")

	flag.IntVar(&parameters.port, "port", 8443, "Webhook server port.")
	flag.StringVar(&parameters.certFile, "tlsCertFile", "/etc/webhook/certs/tls.crt", "File containing the x509 Certificate for HTTPS.")
	flag.StringVar(&parameters.keyFile, "tlsKeyFile", "/etc/webhook/certs/tls.key", "File containing the x509 private key to --tlsCertFile.")
	flag.Parse()

	// Initialize circuit breaker
	circuitBreaker = &CircuitBreaker{
		failureThreshold: 5,                // Open after 5 failures
		successThreshold: 2,                // Close after 2 successes in half-open
		timeout:          30 * time.Second, // Wait 30s before half-open
		state:            StateClosed,
	}

	if len(useKubeConfig) == 0 {
		c, err := rest.InClusterConfig()
		if err != nil {
			panic(err.Error())
		}
		config = c
	} else {
		var kubeconfig string
		if kubeConfigFilePath == "" {
			if home := homedir.HomeDir(); home != "" {
				kubeconfig = filepath.Join(home, ".kube", "config")
			}
		} else {
			kubeconfig = kubeConfigFilePath
		}
		fmt.Println("kubeconfig: " + kubeconfig)
		c, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			panic(err.Error())
		}
		config = c
	}

	cs, err := kubernetes.NewForConfig(config)
	if err != nil {
		panic(err.Error())
	}
	clientSet = cs

	// Start circuit breaker monitor
	go monitorCircuitBreaker()

	// Setup webhook handlers
	mux := http.NewServeMux()
	mux.HandleFunc("/", HandleRoot)
	mux.HandleFunc("/health", HandleHealth)
	mux.HandleFunc("/ready", HandleReady)
	mux.HandleFunc("/mutate", HandleMutate)

	log.Printf("GPU Placeholder Webhook server starting on port %d", parameters.port)
	log.Fatal(http.ListenAndServeTLS(":"+strconv.Itoa(parameters.port), parameters.certFile, parameters.keyFile, mux))
}

// Health check endpoint
func HandleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

// Readiness check endpoint - validates certificate
func HandleReady(w http.ResponseWriter, r *http.Request) {
	// Check certificate validity
	cert, err := tls.LoadX509KeyPair(parameters.certFile, parameters.keyFile)
	if err != nil {
		http.Error(w, "Certificate load error", http.StatusInternalServerError)
		return
	}

	x509Cert, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		http.Error(w, "Certificate parse error", http.StatusInternalServerError)
		return
	}

	// Check if certificate is expired or will expire soon (within 24 hours)
	now := time.Now()
	if now.After(x509Cert.NotAfter) {
		http.Error(w, "Certificate expired", http.StatusInternalServerError)
		return
	}

	if now.Add(24 * time.Hour).After(x509Cert.NotAfter) {
		log.Printf("WARNING: Certificate expires in less than 24 hours: %v", x509Cert.NotAfter)
	}

	// Check circuit breaker state
	if circuitBreaker.State() == StateOpen {
		log.Printf("Readiness check: Circuit breaker is OPEN")
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Ready"))
}

func HandleRoot(w http.ResponseWriter, r *http.Request) {
	status := fmt.Sprintf("GPU Placeholder Webhook is running! Circuit Breaker: %s", circuitBreaker.StateString())
	w.Write([]byte(status))
}

func HandleMutate(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Save request for debugging
	err = os.WriteFile("/tmp/gpu-webhook-request", body, 0644)
	if err != nil {
		log.Printf("Warning: could not save request to file: %v", err)
	}

	var admissionReviewReq v1beta1.AdmissionReview

	if _, _, err := universalDeserializer.Decode(body, nil, &admissionReviewReq); err != nil {
		http.Error(w, fmt.Sprintf("could not deserialize request: %v", err), http.StatusBadRequest)
		return
	} else if admissionReviewReq.Request == nil {
		http.Error(w, "malformed admission review: request is nil", http.StatusBadRequest)
		return
	}

	log.Printf("Processing request - Type: %v, Event: %v, Name: %v, Namespace: %v",
		admissionReviewReq.Request.Kind,
		admissionReviewReq.Request.Operation,
		admissionReviewReq.Request.Name,
		admissionReviewReq.Request.Namespace,
	)

	// ONLY process CREATE operations
	if admissionReviewReq.Request.Operation != v1beta1.Create {
		log.Printf("Skipping non-CREATE operation: %v", admissionReviewReq.Request.Operation)
		admissionReviewResponse := v1beta1.AdmissionReview{
			Response: &v1beta1.AdmissionResponse{
				UID:     admissionReviewReq.Request.UID,
				Allowed: true,
			},
		}
		bytes, _ := json.Marshal(&admissionReviewResponse)
		w.Header().Set("Content-Type", "application/json")
		w.Write(bytes)
		return
	}

	var pod apiv1.Pod
	err = json.Unmarshal(admissionReviewReq.Request.Object.Raw, &pod)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not unmarshal pod on admission request: %v", err), http.StatusBadRequest)
		return
	}

	// Process the pod and get patches
	patches, err := processGPUWorkload(&pod, admissionReviewReq.Request.Namespace, string(admissionReviewReq.Request.UID))
	if err != nil {
		log.Printf("Error processing GPU workload %s: %v", pod.Name, err)
		patches = []patchOperation{}
	}

	patchBytes, err := json.Marshal(patches)
	if err != nil {
		http.Error(w, fmt.Sprintf("could not marshal JSON patch: %v", err), http.StatusInternalServerError)
		return
	}

	admissionReviewResponse := v1beta1.AdmissionReview{
		Response: &v1beta1.AdmissionResponse{
			UID:     admissionReviewReq.Request.UID,
			Allowed: true,
		},
	}

	if len(patches) > 0 {
		admissionReviewResponse.Response.Patch = patchBytes
		patchType := v1beta1.PatchTypeJSONPatch
		admissionReviewResponse.Response.PatchType = &patchType
	}

	bytes, err := json.Marshal(&admissionReviewResponse)
	if err != nil {
		http.Error(w, fmt.Sprintf("marshaling response: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(bytes)
}

func processGPUWorkload(pod *apiv1.Pod, namespace string, requestUID string) ([]patchOperation, error) {
	var patches []patchOperation

	// Check if this is a GPU workload pod (not placeholder)
	if !isGPUWorkload(pod) {
		return patches, nil
	}

	log.Printf("Processing GPU workload pod: %s (Priority: %s) in namespace: %s",
		pod.Name, pod.Spec.PriorityClassName, namespace)

	// Check if this pod already has a scheduled node
	if pod.Spec.NodeName != "" {
		log.Printf("Pod %s already has nodeName: %s, skipping", pod.Name, pod.Spec.NodeName)
		return patches, nil
	}

	// Handle case where pod.Name is empty for ReplicaSet-generated pods
	podIdentifier := pod.Name
	if podIdentifier == "" && pod.GenerateName != "" {
		podIdentifier = pod.GenerateName
	}

	log.Printf("Using pod identifier: %s (Name: %s, GenerateName: %s)", podIdentifier, pod.Name, pod.GenerateName)

	// Use circuit breaker for placeholder deletion
	nodeName, err := circuitBreaker.Call(func() (string, error) {
		return findAndDeleteDeterministicPlaceholder(namespace, podIdentifier, string(pod.UID))
	})

	if err != nil {
		if err.Error() == "circuit breaker is open" {
			log.Printf("Circuit breaker OPEN - skipping placeholder deletion for pod %s", podIdentifier)
		} else {
			log.Printf("Error finding placeholder for pod %s: %v", podIdentifier, err)
		}
		return patches, nil // Fail gracefully
	}

	if nodeName == "" {
		log.Printf("No placeholder pod found for %s - allowing normal scheduling", podIdentifier)
		return patches, nil
	}

	log.Printf("Found placeholder on node: %s, scheduling GPU workload there", nodeName)
	return createPodPatches(pod, nodeName, requestUID), nil
}

func createPodPatches(pod *apiv1.Pod, nodeName string, requestUID string) []patchOperation {
	var patches []patchOperation

	// Add nodeName to the pod spec
	patches = append(patches, patchOperation{
		Op:    "add",
		Path:  "/spec/nodeName",
		Value: nodeName,
	})

	// Create labels map preserving existing labels
	labels := make(map[string]string)

	// Copy existing labels
	if pod.ObjectMeta.Labels != nil {
		for k, v := range pod.ObjectMeta.Labels {
			labels[k] = v
		}
	}

	// Add webhook labels
	labels["gpu-placeholder-webhook"] = "processed"
	labels["scheduled-node"] = nodeName
	labels["processing-time"] = time.Now().Format("20060102-150405")
	labels["webhook-request-uid"] = requestUID

	// Use appropriate operation based on whether labels exist
	labelOp := "add"
	if pod.ObjectMeta.Labels != nil {
		labelOp = "replace"
	}

	patches = append(patches, patchOperation{
		Op:    labelOp,
		Path:  "/metadata/labels",
		Value: labels,
	})

	return patches
}

func isGPUWorkload(pod *apiv1.Pod) bool {
	// Explicitly exclude placeholder pods by priority class
	if pod.Spec.PriorityClassName == "gpu-placeholder-priority" {
		log.Printf("Pod %s has placeholder priority class, skipping", pod.Name)
		return false
	}

	// Exclude placeholder pods by label
	if pod.Labels != nil {
		if app, exists := pod.Labels["app"]; exists && app == "gpu-placeholder" {
			log.Printf("Pod %s has placeholder app label, skipping", pod.Name)
			return false
		}
	}

	// Check for GPU workload priority class
	if pod.Spec.PriorityClassName == "gpu-workload-priority" {
		log.Printf("Pod %s identified as GPU workload by priority class", pod.Name)
		return true
	}

	// Check if pod has app=vnc-rdp label
	if pod.Labels != nil {
		if app, exists := pod.Labels["app"]; exists && app == "vnc-rdp" {
			log.Printf("Pod %s identified as GPU workload by vnc-rdp label", pod.Name)
			return true
		}
	}

	// Check for GPU resource requests
	for _, container := range pod.Spec.Containers {
		if container.Resources.Requests != nil {
			if _, hasGPU := container.Resources.Requests["nvidia.com/gpu"]; hasGPU {
				log.Printf("Pod %s identified as GPU workload by GPU resource request", pod.Name)
				return true
			}
		}
		if container.Resources.Limits != nil {
			if _, hasGPU := container.Resources.Limits["nvidia.com/gpu"]; hasGPU {
				log.Printf("Pod %s identified as GPU workload by GPU resource limit", pod.Name)
				return true
			}
		}
	}

	return false
}

func findAndDeleteDeterministicPlaceholder(namespace, podName, podUID string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// List all placeholder pods
	listOptions := metav1.ListOptions{
		LabelSelector: "app=gpu-placeholder",
	}

	pods, err := clientSet.CoreV1().Pods(namespace).List(ctx, listOptions)
	if err != nil {
		return "", fmt.Errorf("failed to list placeholder pods: %v", err)
	}

	if len(pods.Items) == 0 {
		log.Printf("No placeholder pods found in namespace %s", namespace)
		return "", nil
	}

	// Filter running placeholders with nodes assigned
	var availablePlaceholders []apiv1.Pod
	minAge := 30 * time.Second

	for _, pod := range pods.Items {
		if pod.Status.Phase == apiv1.PodRunning && pod.Spec.NodeName != "" {
			podAge := time.Since(pod.CreationTimestamp.Time)
			if podAge >= minAge {
				availablePlaceholders = append(availablePlaceholders, pod)
			} else {
				log.Printf("Skipping young placeholder pod %s (age: %v)", pod.Name, podAge)
			}
		}
	}

	if len(availablePlaceholders) == 0 {
		log.Printf("No available placeholder pods found in namespace %s", namespace)
		return "", nil
	}

	// Deterministic selection
	hash := hashPodIdentity(podName, podUID)
	selectedIndex := hash % len(availablePlaceholders)
	targetPod := &availablePlaceholders[selectedIndex]

	nodeName := targetPod.Spec.NodeName
	placeholderName := targetPod.Name

	log.Printf("Deterministically selected placeholder pod %s (index %d/%d) on node %s for pod %s",
		placeholderName, selectedIndex, len(availablePlaceholders), nodeName, podName)

	// Check if this placeholder is already being deleted
	_, err = clientSet.CoreV1().Pods(namespace).Get(ctx, placeholderName, metav1.GetOptions{})
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			log.Printf("Placeholder pod %s already deleted, using its node %s", placeholderName, nodeName)
			return nodeName, nil
		}
		return "", fmt.Errorf("failed to check placeholder pod %s: %v", placeholderName, err)
	}

	// Delete the placeholder pod
	deletePolicy := metav1.DeletePropagationForeground
	deleteOptions := metav1.DeleteOptions{
		PropagationPolicy: &deletePolicy,
	}

	err = clientSet.CoreV1().Pods(namespace).Delete(ctx, placeholderName, deleteOptions)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			log.Printf("Placeholder pod %s was already deleted, continuing", placeholderName)
		} else {
			return "", fmt.Errorf("failed to delete placeholder pod %s: %v", placeholderName, err)
		}
	} else {
		log.Printf("Successfully deleted placeholder pod %s", placeholderName)
	}

	return nodeName, nil
}

func hashPodIdentity(podName, podUID string) int {
	identity := podName + podUID
	hash := 0
	for _, char := range identity {
		hash = hash*31 + int(char)
	}
	if hash < 0 {
		hash = -hash
	}
	return hash
}

// Circuit Breaker Methods
func (cb *CircuitBreaker) Call(fn func() (string, error)) (string, error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	// Check current state
	switch cb.state {
	case StateOpen:
		// Check if timeout has passed
		if time.Since(cb.lastFailureTime) > cb.timeout {
			cb.state = StateHalfOpen
			cb.successCount = 0
			log.Printf("Circuit breaker transitioning to HALF-OPEN")
		} else {
			return "", fmt.Errorf("circuit breaker is open")
		}
	}

	// Try the function
	result, err := fn()

	if err != nil {
		cb.onFailure()
		return "", err
	}

	cb.onSuccess()
	return result, nil
}

func (cb *CircuitBreaker) onSuccess() {
	switch cb.state {
	case StateHalfOpen:
		cb.successCount++
		if cb.successCount >= cb.successThreshold {
			cb.state = StateClosed
			cb.failureCount = 0
			log.Printf("Circuit breaker transitioning to CLOSED")
		}
	case StateClosed:
		cb.failureCount = 0
	}
}

func (cb *CircuitBreaker) onFailure() {
	cb.failureCount++
	cb.lastFailureTime = time.Now()

	switch cb.state {
	case StateClosed:
		if cb.failureCount >= cb.failureThreshold {
			cb.state = StateOpen
			log.Printf("Circuit breaker transitioning to OPEN after %d failures", cb.failureCount)
		}
	case StateHalfOpen:
		cb.state = StateOpen
		cb.failureCount = 0
		log.Printf("Circuit breaker transitioning back to OPEN")
	}
}

func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.RLock()
	defer cb.mu.RUnlock()
	return cb.state
}

func (cb *CircuitBreaker) StateString() string {
	cb.mu.RLock()
	defer cb.mu.RUnlock()
	switch cb.state {
	case StateClosed:
		return "CLOSED"
	case StateOpen:
		return "OPEN"
	case StateHalfOpen:
		return "HALF-OPEN"
	default:
		return "UNKNOWN"
	}
}

func monitorCircuitBreaker() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		log.Printf("Circuit breaker state: %s", circuitBreaker.StateString())
	}
}
