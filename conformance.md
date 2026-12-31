# Kubernetes conformance test results

**winKube v0.9.20 · Kubernetes v1.37.4 · 31 December 2026**

**441 of 462 cases passed across the full run and one retest (95.45%).** The full run passed 440 cases (95.24%), failed 22 and skipped none. The OpenAPI case passed on a fresh cluster with the same build. The other 21 cases remain unresolved.

The test used a local Windows x64 build of [commit 4c37b5f](https://github.com/JoelShajan/winKube/commit/4c37b5f1b2b18b608438541b7a67fb281d7b4b09). The [release commit](https://github.com/JoelShajan/winKube/commit/a8a669f2ef34ab67d6ef00a864e669d2969cba8d) has the same source tree. winKube has no Kubernetes conformance certification.

## Full run by test group

| Upstream group | Passed | Failed | Total |
|---|---:|---:|---:|
| sig-api-machinery | 99 | 1 | 100 |
| sig-apps | 58 | 2 | 60 |
| sig-architecture | 1 | 0 | 1 |
| sig-auth | 27 | 0 | 27 |
| sig-cli | 17 | 0 | 17 |
| sig-instrumentation | 4 | 0 | 4 |
| sig-network | 47 | 0 | 47 |
| sig-node | 104 | 0 | 104 |
| sig-scheduling | 11 | 0 | 11 |
| sig-storage | 72 | 19 | 91 |
| **Total** | **440** | **22** | **462** |

## Cases that failed in the full run

### OpenAPI discovery · Passed on retest

The [multiple-version CRD test](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/apimachinery/crd_publish_openapi.go#L316-L328) verified that both versions appeared in the OpenAPI schema. During cleanup, the Linux test client timed out while opening a TCP connection to read `/openapi/v2`. The case passed on a fresh cluster. The cause of the timeout remains unknown.

### Storage

The winKube Docker adapter could not enforce the requested SELinux labels. The worker reported `UnsupportedSpec` for each Pod. All 19 Pods stayed Pending. The tests timed out before the containers could check the files.

| Cases | Requested label | What the tests check |
|---:|---|---|
| 14 | `s0` | [emptyDir](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/common/storage/empty_dir.go) directory permissions on disk and in memory. The file tests cover modes `0644`, `0666` and `0777` as root and as a non-root user on both media. |
| 5 | `s0:c0,c1` | [subPath](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/storage/subpath.go) reads from ConfigMap, Secret, Downward API and projected volumes. One ConfigMap case mounts over an existing file. |

### Jobs

Two [Job tests](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/apps/job.go) use a [privileged container](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/framework/job/fixtures.go#L185-L197) to share a file across Pod attempts. The [API server configuration](src/components.rs) disables privileged containers. The API server rejected both Jobs at `spec.template.spec.containers[0].securityContext.privileged` before creating any Pods.

One test checks whether a Job can ignore a Pod failure with the `DisruptionTarget` condition. The other checks whether a container exit code can fail the Job early. Neither test reached the policy check.

## Test environment

The control plane and worker ran as native Windows processes on one Windows 11 x64 PC. Three logical nodes shared a Docker Desktop Linux engine. The run used IPv4 and Docker Engine 29.8.2. It did not cover external CRI services or separate physical hosts.

The [official Linux amd64 test archive](https://dl.k8s.io/v1.37.4/kubernetes-test-linux-amd64.tar.gz) supplied `e2e.test` and Ginkgo. The test client ran in a separate container with Linux [kubectl v1.37.4](https://dl.k8s.io/v1.37.4/bin/linux/amd64/kubectl). Ginkgo ran with five processes and seed `941`. The only test filter was `--focus=\[Conformance\]`. All 462 case names matched the [upstream catalog](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/conformance/testdata/conformance.yaml). The upstream binaries and tests were unchanged.

Ginkgo listed 2,744 skipped tests outside the conformance selection. No conformance case was skipped. The suite ran for 1 hour, 6 minutes and 14 seconds.

## Separate checks

All 14 additional upstream cases passed on this build. They covered Job suspension and replacement, Service routing and restartable init container probes. These cases fall outside the conformance selection.

The local ZIP used for the full run had SHA-256 `167429989988ef51272377265d99e91c0cf79bad27925400f4d1cecc455d41d4`. GitHub Actions built the public packages separately. Use the [release checksums](https://github.com/JoelShajan/winKube/releases/download/v0.9.20/SHA256SUMS) to verify a download.
