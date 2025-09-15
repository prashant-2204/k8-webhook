

## 📋 Deployment Steps (Tested & Working):

### 1. Generate TLS Certificates:
```bash
cd gpu-placeholder-webhook
./tls/generate-certificates.sh
```

### 2. Deploy :
```bash
# Apply RBAC
kubectl apply -f rbac.yaml

# Apply TLS secret
kubectl apply -f tls/gpu-placeholder-webhook-tls.yaml

# Deploy webhook
kubectl apply -f deployment.yaml

# Wait for ready
kubectl wait --for=condition=Available deployment/gpu-placeholder-webhook -n remote-desktop --timeout=60s

# Register webhook
kubectl apply -f webhook-with-ca.yaml
```

### 3. Verify Working:
```bash
# Check webhook status
kubectl get pods -n remote-desktop -l app=gpu-placeholder-webhook

# Test with GPU workload - should see webhook activity
kubectl logs -n remote-desktop deployment/gpu-placeholder-webhook -f
```

## 🎯 Expected Behavior:

1. **GPU Workload Created** → Webhook detects `app=vnc-rdp` label
2. **Placeholder Deleted** → Frees up GPU node
3. **Workload Scheduled** → Directly to freed node
4. **Result** → Faster startup on pre-warmed nodes

## ⚠️ Important Notes:

- **"UnexpectedAdmissionError"** events are normal - Kubernetes retries webhook calls
- **Final pod should be "Running"** - indicates success
- **Placeholder pods get recreated** on different nodes automatically
- **Webhook only triggers** for pods with `app=vnc-rdp` in `remote-desktop` namespace
