#!/bin/bash

# Use CFSSL to generate certificates for GPU Placeholder Webhook

set -e

echo "Generating certificates for GPU Placeholder Webhook..."

# Check if running in Docker or have cfssl installed
if ! command -v cfssl &> /dev/null; then
    echo "CFSSL not found. Running in Docker container..."
    
    docker run -it --rm -v ${PWD}:/work -w /work debian bash -c "
        apt-get update && apt-get install -y curl &&
        curl -L https://github.com/cloudflare/cfssl/releases/download/v1.5.0/cfssl_1.5.0_linux_amd64 -o /usr/local/bin/cfssl && 
        curl -L https://github.com/cloudflare/cfssl/releases/download/v1.5.0/cfssljson_1.5.0_linux_amd64 -o /usr/local/bin/cfssljson && 
        chmod +x /usr/local/bin/cfssl && 
        chmod +x /usr/local/bin/cfssljson &&
        
        # Generate CA
        cfssl gencert -initca ./tls/ca-csr.json | cfssljson -bare /tmp/ca &&
        
        # Generate webhook certificate
        cfssl gencert \
          -ca=/tmp/ca.pem \
          -ca-key=/tmp/ca-key.pem \
          -config=./tls/ca-config.json \
          -hostname=\"gpu-placeholder-webhook,gpu-placeholder-webhook.remote-desktop.svc.cluster.local,gpu-placeholder-webhook.remote-desktop.svc,localhost,127.0.0.1\" \
          -profile=default \
          ./tls/ca-csr.json | cfssljson -bare /tmp/gpu-placeholder-webhook &&
        
        # Copy certificates to host
        cp /tmp/ca.pem ./tls/ &&
        cp /tmp/gpu-placeholder-webhook.pem ./tls/ &&
        cp /tmp/gpu-placeholder-webhook-key.pem ./tls/
    "
else
    echo "Using local CFSSL installation..."
    
    # Generate CA
    cfssl gencert -initca ./tls/ca-csr.json | cfssljson -bare /tmp/ca
    
    # Generate webhook certificate
    cfssl gencert \
      -ca=/tmp/ca.pem \
      -ca-key=/tmp/ca-key.pem \
      -config=./tls/ca-config.json \
      -hostname="gpu-placeholder-webhook,gpu-placeholder-webhook.remote-desktop.svc.cluster.local,gpu-placeholder-webhook.remote-desktop.svc,localhost,127.0.0.1" \
      -profile=default \
      ./tls/ca-csr.json | cfssljson -bare /tmp/gpu-placeholder-webhook
    
    # Copy certificates
    cp /tmp/ca.pem ./tls/
    cp /tmp/gpu-placeholder-webhook.pem ./tls/
    cp /tmp/gpu-placeholder-webhook-key.pem ./tls/
fi

# Create Kubernetes secret YAML
echo "Creating Kubernetes secret YAML..."
cat <<EOF > ./tls/gpu-placeholder-webhook-tls.yaml
apiVersion: v1
kind: Secret
metadata:
  name: gpu-placeholder-webhook-tls
  namespace: remote-desktop
type: Opaque
data:
  tls.crt: $(cat ./tls/gpu-placeholder-webhook.pem | base64 | tr -d '\n')
  tls.key: $(cat ./tls/gpu-placeholder-webhook-key.pem | base64 | tr -d '\n') 
EOF

# Generate webhook configuration with CA bundle
echo "Generating webhook configuration with CA bundle..."
ca_pem_b64="$(openssl base64 -A <"./tls/ca.pem")"

sed -e 's@${CA_PEM_B64}@'"$ca_pem_b64"'@g' <"webhook.yaml" > webhook-with-ca.yaml

echo "Certificate generation completed!"
echo "Files created:"
echo "  - ./tls/ca.pem (CA certificate)"
echo "  - ./tls/gpu-placeholder-webhook.pem (Webhook certificate)"
echo "  - ./tls/gpu-placeholder-webhook-key.pem (Webhook private key)"
echo "  - ./tls/gpu-placeholder-webhook-tls.yaml (Kubernetes secret)"
echo "  - ./webhook-with-ca.yaml (Webhook configuration with CA bundle)"
echo ""
echo "Next steps:"
echo "1. kubectl apply -f ./tls/gpu-placeholder-webhook-tls.yaml"
echo "2. kubectl apply -f ./webhook-with-ca.yaml"
