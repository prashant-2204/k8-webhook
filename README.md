# GPU Placeholder Webhook

A Kubernetes mutating admission webhook that optimizes GPU workload scheduling by replacing placeholder pods with actual workloads on pre-warmed nodes.

## How It Works

1. **Placeholder Pods**: Lightweight placeholder pods (`app=gpu-placeholder`) run on GPU nodes to keep them warm
2. **GPU Workload Detection**: When a GPU workload pod (`app=vnc-rdp` or `priorityClassName=gpu-workload-priority`) is created
3. **Smart Scheduling**: The webhook finds a placeholder pod, gets its node, deletes the placeholder, and schedules the workload directly to that node
4. **Faster Startup**: GPU workloads start faster on pre-warmed nodes with cached images

## Architecture

```
User: kubectl apply -f gpu-workload.yaml
                    ↓
Kubernetes API Server: "New pod being created"
                    ↓
API Server: "Webhook registered, check first"
                    ↓
Webhook Request: "This pod is being created, modify?"
                    ↓
Webhook Logic:
   - Check: Is this a GPU workload? (app=vnc-rdp)
   - Find: Where is placeholder pod? (node-123)
   - Delete: Remove placeholder pod
   - Return: Patch with "nodeName: node-123"
                    ↓
API Server: Apply patch, schedule pod directly to node-123
                    ↓
Kubelet (node-123): Start pod (image already cached!)
```

## Prerequisites

- Kubernetes cluster with GPU nodes
- RBAC permissions to create webhooks and manage pods
- TLS certificates for webhook security
- CFSSL for certificate generation (or Docker)

## Installation

### 1. Generate TLS Certificates

```bash
cd gpu-placeholder-webhook
./tls/generate-certificates.sh
```

### 2. Build and Push Docker Image

```bash
# Build the image
docker build -t your-registry/gpu-placeholder-webhook:latest .

# Push to your registry
docker push your-registry/gpu-placeholder-webhook:latest
```

### 3. Update Deployment Configuration

Edit `deployment.yaml` and update the image reference:
```yaml
image: your-registry/gpu-placeholder-webhook:latest
```

### 4. Deploy to Kubernetes

```bash
# Apply RBAC
kubectl apply -f rbac.yaml

# Apply TLS secret
kubectl apply -f ./tls/gpu-placeholder-webhook-tls.yaml

# Deploy webhook
kubectl apply -f deployment.yaml

# Register webhook (use the generated file with CA bundle)
kubectl apply -f webhook-with-ca.yaml
```

## Configuration

### Webhook Targeting

The webhook is configured to target:
- **Namespace**: `remote-desktop`
- **Pods with label**: `app=vnc-rdp`
- **Operations**: Pod CREATE only

### GPU Workload Detection

A pod is considered a GPU workload if it has:
1. Label `app=vnc-rdp` (primary check)
2. Priority class `gpu-workload-priority` (secondary check)
3. GPU resource requests/limits (tertiary check)

### Placeholder Pod Requirements

Placeholder pods must have:
- Label `app=gpu-placeholder`
- Running status with assigned node
- GPU resource allocation

## Testing

### 1. Deploy Placeholder Pod

```bash
kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: gpu-placeholder
  namespace: remote-desktop
spec:
  replicas: 1
  selector:
    matchLabels:
      app: gpu-placeholder
  template:
    metadata:
      annotations:
        cluster-autoscaler.kubernetes.io/safe-to-evict: "true"
      labels:
        app: gpu-placeholder
    spec:
      containers:
      - name: placeholder
        image: registry.nferx.com/gitops/guacamole-client/guac-rdp-pod-gpu-libre:2.3.4
        command: ["sh", "-c", "sleep infinity"]
        resources:
          requests:
            cpu: "100m"
            memory: "128Mi"
            nvidia.com/gpu: "1"
          limits:
            memory: "128Mi"
            nvidia.com/gpu: "1"
      nodeSelector:
        cloud.google.com/gke-accelerator: nvidia-tesla-t4
        cloud.google.com/gke-nodepool: guact4
      priorityClassName: gpu-placeholder-priority
      tolerations:
      - effect: NoSchedule
        key: nvidia.com/gpu
        operator: Exists
EOF
```

### 2. Test GPU Workload

```bash
kubectl apply -f test-gpu-workload.yaml
```

### 3. Verify Webhook Operation

```bash
# Check webhook logs
kubectl logs -n remote-desktop deployment/gpu-placeholder-webhook

# Check if placeholder was deleted
kubectl get pods -n remote-desktop -l app=gpu-placeholder

# Check if GPU workload was scheduled to the right node
kubectl get pods -n remote-desktop -l app=vnc-rdp -o wide
```

## Monitoring

### Webhook Logs

```bash
kubectl logs -n remote-desktop deployment/gpu-placeholder-webhook -f
```

### Key Log Messages

- `Processing GPU workload pod: <name>` - GPU workload detected
- `Found placeholder pod <name> running on node <node>` - Placeholder found
- `Successfully deleted placeholder pod <name>` - Placeholder removed
- `Pod <name> is not a GPU workload, skipping` - Non-GPU pod ignored

### Troubleshooting

1. **Webhook not triggering**:
   - Check webhook configuration: `kubectl get mutatingwebhookconfiguration gpu-placeholder-webhook -o yaml`
   - Verify namespace and label selectors

2. **Certificate issues**:
   - Check TLS secret: `kubectl get secret -n remote-desktop gpu-placeholder-webhook-tls`
   - Verify CA bundle in webhook config

3. **RBAC permissions**:
   - Check service account: `kubectl get sa -n remote-desktop gpu-placeholder-webhook`
   - Verify cluster role binding

4. **No placeholder pods found**:
   - Ensure placeholder deployment is running
   - Check placeholder pod labels and status

## Security Considerations

- Webhook runs with minimal privileges
- TLS encryption for all communications
- Non-root container execution
- Resource limits applied
- Fail-safe behavior (allows pod creation even if webhook fails)

## Performance Impact

- Minimal latency added to pod creation (~50-100ms)
- Reduces GPU workload startup time significantly
- Memory footprint: ~64MB per webhook replica
- CPU usage: <50m during normal operation

## Customization

### Different GPU Types

Update the `nodeSelector` in placeholder deployment:
```yaml
nodeSelector:
  cloud.google.com/gke-accelerator: nvidia-tesla-v100  # Change GPU type
```

### Multiple Placeholder Strategies

Deploy multiple placeholder deployments for different GPU types or zones.

### Custom Priority Classes

Update the `isGPUWorkload` function to detect your custom priority classes.

## Files Structure

```
gpu-placeholder-webhook/
├── main.go                          # Main webhook logic
├── go.mod                           # Go module dependencies
├── Dockerfile                       # Container image build
├── rbac.yaml                        # RBAC permissions
├── deployment.yaml                  # Webhook deployment
├── webhook.yaml                     # Webhook configuration template
├── test-gpu-workload.yaml          # Test GPU workload pod
├── tls/
│   ├── ca-config.json              # CFSSL CA configuration
│   ├── ca-csr.json                 # Certificate signing request
│   └── generate-certificates.sh    # Certificate generation script
└── README.md                       # This file
```
