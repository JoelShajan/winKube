# Workload identity

Use a ServiceAccount to give a Pod its own identity. Kubernetes selects the namespace's `default` account unless you set `spec.serviceAccountName`. Use a dedicated account if the application needs extra permissions.

The Docker worker supports the mounts on this page. The [external CRI adapter](external-cri.md) cannot mount projected files.

## Check API access

Start a Docker worker with `winkube up --engine docker`. Check that the name `reader` is free in the `default` namespace.

```powershell
winkube kubectl create serviceaccount reader -n default
winkube kubectl auth can-i list pods --as=system:serviceaccount:default:reader -n default
```

A new account normally returns `no`. The command checks authorization without displaying a token. Grant only the permissions the application needs. Set the account on the Pod or in the controller's Pod template.

```yaml
spec:
  serviceAccountName: reader
```

The default mount is `/var/run/secrets/kubernetes.io/serviceaccount`. It contains the API token in `token`, the CA certificate in `ca.crt` and the Pod namespace in `namespace`. Use the in-cluster configuration in a Kubernetes client library. Reopen files to read updates. Do not put credentials in logs.

If the application needs no API access, set `automountServiceAccountToken: false` in the Pod spec. This disables only the automatic mount. A Pod setting takes precedence over the ServiceAccount setting.

Delete the example account after you remove the Pods that use it.

```powershell
winkube kubectl delete serviceaccount reader -n default
```

## Request a token for another service

Set the audience to the identifier the receiving service expects. Mount the volume as a read-only directory in the container that needs it. This Pod spec fragment uses the API's default token lifetime.

```yaml
spec:
  automountServiceAccountToken: false
  volumes:
    - name: identity
      projected:
        sources:
          - serviceAccountToken:
              audience: example.invalid
              path: token
```

The API binds each token to the Pod UID. The worker requests a replacement before expiry. A `subPath` mount keeps its original file and can expire. Use [TokenReview](https://kubernetes.io/docs/concepts/security/service-accounts/#authenticating-service-account-credentials) when a service must check that the bound Pod still exists.

## Mount certificates

Use a [projected volume](https://kubernetes.io/docs/concepts/storage/projected-volumes/) to supply trust anchors or a client certificate.

- Select a `clusterTrustBundle` by name or by signer and labels. For a signer, `labelSelector: {}` selects all matching bundles. Omitting the selector selects none. A missing required bundle keeps the Pod waiting.
- Set `podCertificate.signerName` to a signer that processes PodCertificateRequests in this cluster. winKube does not install a signer. Use `credentialBundlePath` to read the private key and certificate chain together. Reopen the bundle when it changes.

If the Pod stays Pending, check its events with `winkube kubectl describe pod <name>`. Check the signer with `winkube kubectl get podcertificaterequests`. Docker keeps volumes that contain a token or a private key on a memory filesystem. Treat access to the Docker engine as access to those credentials.
