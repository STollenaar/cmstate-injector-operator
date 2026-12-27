# cmstate-injector-operator

A Kubernetes operator that renders ConfigMaps from reusable templates, using values taken from pod annotations, and removes them once no pods need them.

## Description

Some workloads need a ConfigMap that is nearly identical everywhere except for a few values. The motivating example is the [Vault Agent Injector](https://developer.hashicorp.com/vault/docs/platform/k8s/injector): a custom agent config has to be supplied as a ConfigMap, and usually differs between apps only by role name.

Instead of maintaining one ConfigMap per app, you write a single cluster-wide `CMTemplate` and annotate your pods. The operator then:

- renders a ConfigMap in the pod's namespace from the template and the pod's annotations;
- sets an annotation of your choice on the pod to the name of that ConfigMap;
- shares the ConfigMap between pods that have the same values;
- deletes the ConfigMap when the last pod using it is gone.

## How it works

| Resource | Scope | Created by | Purpose |
| --- | --- | --- | --- |
| `CMTemplate` | Cluster | You | The ConfigMap contents, with placeholders and the annotations that fill them |
| `CMState` | Namespaced | The operator | Tracks one rendered ConfigMap and the pods using it (its *audience*) |

Both belong to the API group `cache.spicedelver.me/v1alpha1`.

**When a pod is created**, a mutating webhook checks for the `cache.spicedelver.me/cmtemplate` annotation. If it is present, the webhook looks up the template, creates a `CMState` or adds the pod to an existing one, and sets the template's `targetAnnotation` on the pod. The controller then renders the ConfigMap, which has the same name as the `CMState`.

**When a pod is deleted**, the webhook removes it from the audience, unless its owner (ReplicaSet, StatefulSet, DaemonSet or Deployment) is still running replicas. When the audience is empty, the controller deletes both the ConfigMap and the `CMState`. The `CMState` owns its ConfigMap, so deleting a `CMState` by hand removes the ConfigMap too.

Names have the form `cmstate-<template>-<hash>`, where the hash covers the values of the template's `annotationreplace` annotations. Pods with different values therefore get separate ConfigMaps. If the template has no `annotationreplace` entries, the hash is omitted.

## Installation

### Prerequisites

- A Kubernetes cluster and Helm 3
- A TLS certificate for the webhook, trusted by the API server. The steps below use [cert-manager](https://cert-manager.io/).

### Helm

1. Create the namespace and exclude it from the webhook, so that the operator's own pods can start while the webhook is unavailable:

   ```sh
   kubectl create namespace cmstate-operator
   kubectl label namespace cmstate-operator cmstate.spicedelver.me=opt-out
   ```

2. Create a certificate for the webhook service:

   ```yaml
   apiVersion: cert-manager.io/v1
   kind: Issuer
   metadata:
     name: cmstate-operator-selfsigned
     namespace: cmstate-operator
   spec:
     selfSigned: {}
   ---
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata:
     name: cmstate-operator-webhook
     namespace: cmstate-operator
   spec:
     secretName: cmstate-operator-webhook-tls
     dnsNames:
       - cmstate-operator-service.cmstate-operator.svc
     issuerRef:
       kind: Issuer
       name: cmstate-operator-selfsigned
   ```

3. Save the following as `values.yaml`. It mounts the certificate and lets cert-manager inject the CA into the webhook configuration:

   ```yaml
   webhook:
     annotations:
       cert-manager.io/inject-ca-from: cmstate-operator/cmstate-operator-webhook

   deployment:
     pod:
       volumes:
         - name: webhook-certs
           mountPath: /tmp/k8s-webhook-server/serving-certs
           secret:
             secretName: cmstate-operator-webhook-tls
   ```

4. Install the chart:

   ```sh
   helm repo add cmstate-operator https://stollenaar.github.io/cmstate-injector-operator
   helm install cmstate-operator cmstate-operator/cmstate-operator \
     --namespace cmstate-operator --values values.yaml
   ```

See [`values.yaml`](charts/cmstate-operator/values.yaml) for all chart options.

> **Warning:** The chart's `webhook.failurePolicy` defaults to `Fail`: while the operator is unavailable, pods cannot be created or deleted in any namespace that has not opted out. Opt out critical namespaces such as `kube-system` and `cert-manager`.

Set `webhook.failurePolicy: Ignore` to let those requests through instead. Annotated pods created during an outage then do not get their ConfigMap annotation, and deleted pods are not removed from the audience.

### Opting out a namespace

With the Helm chart, the webhook ignores namespaces that have this label:

```sh
kubectl label namespace <namespace> cmstate.spicedelver.me=opt-out
```

## Usage

This example gives each app its own Vault Agent config.

1. Create a template:

   ```yaml
   apiVersion: cache.spicedelver.me/v1alpha1
   kind: CMTemplate
   metadata:
     name: vault-aws-agent
   spec:
     template:
       # Set on the pod, with the name of the rendered ConfigMap as its value
       targetAnnotation: vault.hashicorp.com/agent-configmap
       # Pod annotation -> placeholder that its value replaces
       annotationreplace:
         vault.hashicorp.com/role: "{internal_role_name}"
         vault.hashicorp.com/aws-role: "{aws_role_name}"
       # Data of the rendered ConfigMap (shortened here)
       cmtemplate:
         config.hcl: |
           auto_auth {
             method "kubernetes" {
               config = {
                 role = "{internal_role_name}"
               }
             }
           }
           template {
             destination = "/vault/secrets/aws"
             contents    = "{{ with secret \"aws/creds/{aws_role_name}\" }}{{ .Data.access_key }}{{ end }}"
           }
   ```

2. Reference it from your workload's **pod template**:

   ```yaml
   apiVersion: apps/v1
   kind: Deployment
   metadata:
     name: my-app
   spec:
     selector:
       matchLabels:
         app: my-app
     template:
       metadata:
         labels:
           app: my-app
         annotations:
           cache.spicedelver.me/cmtemplate: vault-aws-agent
           vault.hashicorp.com/role: internal-app
           vault.hashicorp.com/aws-role: MyAppRole
       spec:
         containers:
           - name: my-app
             image: nginx
   ```

3. Inspect the result:

   ```sh
   kubectl get cmstates,configmaps
   ```

### `CMTemplate` fields

All fields are under `spec.template` and are required.

| Field | Description |
| --- | --- |
| `targetAnnotation` | Pod annotation that receives the ConfigMap name |
| `annotationreplace` | Map of pod annotation to the placeholder text it replaces. Placeholders are matched literally, so any unique string works |
| `cmtemplate` | Map of ConfigMap key to its templated contents |

### Limitations

- **Annotation values must be valid label values**, because they are stored as labels on the `CMState`: at most 63 characters, using only alphanumerics, `-`, `_` and `.`. Values containing `/`, such as ARNs or paths, are rejected.
- **A missing annotation renders as an empty string.** It does not cause an error.
- **Referencing a `CMTemplate` that does not exist fails the webhook call**, which blocks the pod when the failure policy is `Fail`.
- **Template changes are not applied to existing ConfigMaps.** They take effect only when a ConfigMap is next created.

## Development

You need Go 1.24+, Docker and kubectl. The Makefile downloads the other build tools into `bin/`. Run `make help` to list every target.

| Command | Description |
| --- | --- |
| `make build` | Build the manager binary |
| `make test` | Run unit and envtest tests |
| `make test-e2e` | Run end-to-end tests in a temporary [Kind](https://kind.sigs.k8s.io/) cluster |
| `make lint` | Run golangci-lint |
| `make manifests generate` | Regenerate CRDs, RBAC and deepcopy code after changing the API types |
| `make docker-build IMG=<image>` | Build the container image |

The CRDs in `charts/cmstate-operator/templates` are separate from the generated ones in `config/crd/bases`, so update both when the API changes.

### Project layout

| Path | Contents |
| --- | --- |
| `api/v1alpha1` | `CMTemplate` and `CMState` types |
| `internal/webhook` | Pod mutating webhook |
| `internal/controller` | Reconcilers, including ConfigMap rendering and cleanup |
| `charts/cmstate-operator` | Helm chart |
| `config` | Kustomize manifests |

### Deploying with Kustomize

With [cert-manager](https://cert-manager.io/) installed in the cluster, `make deploy IMG=<image>` deploys the manifests in `config/default`, including the webhook certificate. `make undeploy` removes the deployment.

### Releasing

Update `version` and `appVersion` in [`Chart.yaml`](charts/cmstate-operator/Chart.yaml), then push a matching `cmstate-operator-<version>` tag. GitHub Actions builds and signs the image, pushes it to `public.ecr.aws/x4a1o1q2/cmstate-operator`, and publishes the Helm chart.

## License

Copyright 2025. Licensed under the [Apache License 2.0](LICENSE).
