# Kubernetes conformance test results

**Kubernetes v1.37.4** · winKube has no Kubernetes conformance certification.

**All 462 Kubernetes v1.37.4 conformance cases passed with Linux workers.** The experimental configuration passed 462/462 in each of two complete runs. The v0.9.21 candidates passed all 462 distinct cases across the full run and a focused retest.

| Configuration | Date | Runner | Passed | Failed | Selected skips | Suite time |
|---|---|---|---:|---:|---:|---:|
| v0.9.21 candidate with Linux workers | 1 Jan 2027 | Hydrophone v0.8.0 | 461 | 1 | 0 | 1 h 14 m 10 s |
| Experimental Linux workers | 1 Jan 2027 | Hydrophone v0.8.0 | 462 | 0 | 0 | 1 h 08 m 34 s |
| Experimental Linux workers | 1 Jan 2027 | Direct Ginkgo 2.32.0 | 462 | 0 | 0 | 1 h 08 m 49 s |
| v0.9.20 with Docker Desktop | 31 Dec 2026 | Direct Ginkgo | 440 | 22 | 0 | 1 h 06 m 14 s |

All four full runs selected the same 462 tests from the [upstream catalog](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/conformance/testdata/conformance.yaml). Ginkgo reported 2,744 other specs as skipped because they fell outside the conformance selection. The table excludes retests.

## v0.9.21 with external Linux workers

The Windows ZIP started the control plane with `winkube up`. Two Fedora 45 guests ran upstream kubelet and kube-proxy v1.37.4 with containerd v2.4.4 and SELinux enforcing. The guests used the [external Linux worker configuration](docs/linux/README.md) with privileged admission on an isolated network. Each guest had 3 vCPUs and 3 GiB of RAM. Both ran on one physical Windows PC. Docker Desktop was off.

Hydrophone used the official `registry.k8s.io/conformance:v1.37.4` image with two parallel processes and seed `1798806723`. The guest running the test client stopped reporting for 67 seconds. The [multi-version OpenAPI case](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/apimachinery/crd_publish_openapi.go#L316-L328) reported a deadline during CRD deletion when the guest resumed. A separate containerd exercise reproduced guest stalls with Kubernetes stopped.

After the enrollment checks changed, both nodes rejoined using the updated ZIP. All nine OpenAPI publication cases passed in a separate Hydrophone run with seed `1798811528`. The table retains the original full-run result.

## Experimental Windows control plane with Linux workers

The API server, scheduler, controller manager and etcd ran as native Windows processes on one Windows 11 x64 PC. The binaries came from the [v0.9.20 release](https://github.com/JoelShajan/winKube/releases/tag/v0.9.20). A local supervisor build initialized API aggregation independently of the runtime. The isolated test configuration added remote kubelet credentials and authenticated network relays. It allowed privileged Pods only in this test cluster.

Two Fedora Linux 45 VMs ran on the same PC. Each had 3 vCPUs and 3 GiB of RAM. Both used upstream kubelet and kube-proxy v1.37.4, containerd v2.4.4 and CNI bridge networking. SELinux was in enforcing mode. Docker Desktop was off. These runs did not exercise the winKube worker, its external CRI client or separate physical hosts.

Both runs used two parallel processes and unmodified upstream tests. Neither run used a skip filter or needed a retest.

- Direct Ginkgo ran in the first guest with seed `941`.
- [Hydrophone](https://github.com/kubernetes-sigs/hydrophone/releases/tag/v0.8.0) ran `registry.k8s.io/conformance:v1.37.4` in a Pod with seed `1798791563`. One guest reported a 29-second CPU stall. It recovered without intervention and the suite continued.

The JUnit reports matched all 462 test names. Each report also contained nine successful suite setup, teardown and reporting entries. The totals exclude those entries.

## Experimental and Docker runs by test group

| Upstream group | Hydrophone passed | Direct Ginkgo passed | Docker Desktop passed | Total cases |
|---|---:|---:|---:|---:|
| sig-api-machinery | 100 | 100 | 99 | 100 |
| sig-apps | 60 | 60 | 58 | 60 |
| sig-architecture | 1 | 1 | 1 | 1 |
| sig-auth | 27 | 27 | 27 | 27 |
| sig-cli | 17 | 17 | 17 | 17 |
| sig-instrumentation | 4 | 4 | 4 | 4 |
| sig-network | 47 | 47 | 47 | 47 |
| sig-node | 104 | 104 | 104 | 104 |
| sig-scheduling | 11 | 11 | 11 | 11 |
| sig-storage | 91 | 91 | 72 | 91 |
| **Total** | **462** | **462** | **440** | **462** |

## winKube v0.9.20 with Docker Desktop

The full run passed 440 of 462 cases (95.24%). The OpenAPI case passed on a fresh cluster with the same build. Across both attempts, 441 distinct cases passed (95.45%). The remaining 21 cases cover SELinux labels and privileged Jobs.

The test used a local Windows x64 build of [commit 4c37b5f](https://github.com/JoelShajan/winKube/commit/4c37b5f1b2b18b608438541b7a67fb281d7b4b09). The [release commit](https://github.com/JoelShajan/winKube/commit/a8a669f2ef34ab67d6ef00a864e669d2969cba8d) has the same source tree.

### Cases that failed with Docker Desktop

#### OpenAPI discovery · Passed on retest

The [multiple-version CRD test](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/apimachinery/crd_publish_openapi.go#L316-L328) verified that both versions appeared in the OpenAPI schema. During cleanup, the Linux test client timed out while opening a TCP connection to read `/openapi/v2`. The case passed on a fresh cluster. The cause of the timeout remains unknown.

#### Storage

The winKube Docker adapter could not enforce the requested SELinux labels. The worker reported `UnsupportedSpec` for each Pod. All 19 Pods stayed Pending. The tests timed out before the containers could check the files.

| Cases | Requested label | What the tests check |
|---:|---|---|
| 14 | `s0` | [emptyDir](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/common/storage/empty_dir.go) directory permissions on disk and in memory. The file tests cover modes `0644`, `0666` and `0777` as root and as a non-root user on both media. |
| 5 | `s0:c0,c1` | [subPath](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/storage/subpath.go) reads from ConfigMap, Secret, Downward API and projected volumes. One ConfigMap case mounts over an existing file. |

#### Jobs

Two [Job tests](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/apps/job.go) use a [privileged container](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/e2e/framework/job/fixtures.go#L185-L197) to share a file across Pod attempts. The [v0.9.20 API server configuration](https://github.com/JoelShajan/winKube/blob/v0.9.20/src/components.rs) disables privileged containers. The API server rejected both Jobs at `spec.template.spec.containers[0].securityContext.privileged` before creating any Pods.

One test checks whether a Job can ignore a Pod failure with the `DisruptionTarget` condition. The other checks whether a container exit code can fail the Job early. Neither test reached the policy check.

### Docker test environment

The control plane and worker ran as native Windows processes on one Windows 11 x64 PC. Three logical nodes shared a Docker Desktop Linux engine. The run used IPv4 and Docker Engine 29.8.2. It did not cover external CRI services or separate physical hosts.

The [official Linux amd64 test archive](https://dl.k8s.io/v1.37.4/kubernetes-test-linux-amd64.tar.gz) supplied `e2e.test` and Ginkgo. The test client ran in a separate container with Linux [kubectl v1.37.4](https://dl.k8s.io/v1.37.4/bin/linux/amd64/kubectl). Ginkgo ran with five processes and seed `941`. The only test filter was `--focus=\[Conformance\]`.

### Separate checks

All 14 additional upstream cases passed on this build. They covered Job suspension and replacement, Service routing and restartable init container probes. These cases fall outside the conformance selection.

The local ZIP used for the full run had SHA-256 `167429989988ef51272377265d99e91c0cf79bad27925400f4d1cecc455d41d4`. GitHub Actions built the public packages separately. Use the [release checksums](https://github.com/JoelShajan/winKube/releases/download/v0.9.20/SHA256SUMS) to verify a download.
