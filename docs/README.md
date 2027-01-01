# winKube documentation

winKube runs a Kubernetes control plane directly on Windows. Use it to test manifests and inspect Kubernetes resources. Run Linux containers locally with Docker Desktop or a compatible CRI service. You can also connect dedicated Linux hosts.

| Task | Guide |
|---|---|
| Install winKube and connect kubectl | [Quick start](quick-start.md) |
| Join external Linux kubelets over SSH | [Linux workers](linux/README.md) |
| Connect a local runtime over a Windows named pipe | [External CRI](external-cri.md) |
| Run a web server and forward two ports | [Deploy an application](workloads.md#deploy-an-application) |
| Measure usage and autoscale a Deployment | [Metrics and autoscaling](metrics.md) |
| Spread replicas and drain a worker on one PC | [Local nodes](nodes.md) |
| Check node capacity and schedule a waiting Pod | [Resource requests and scheduling](scheduling.md) |
| Share files in a Pod and keep data across restarts | [Multi-container Pods and storage](pods.md) |
| Connect Pods by Service name | [Networking and DNS](networking.md) |
| Restrict traffic between workloads | [NetworkPolicy](network-policy.md) |
| Run a task that exits | [Run a Job](workloads.md#run-a-job) |
| Review permissions and local data handling | [Lab security](security.md) |
| Trace a container restart or collect a diagnostic report | [Logs and events](logging.md) |
| Diagnose a startup or workload failure | [Troubleshooting](troubleshooting.md) |

Use trusted images and test data in a local lab.

## Engineering guides

| Topic | Guide |
|---|---|
| Rust and Go responsibilities | [Source guide](source.md) and [language decision](../DECISIONS.md#languages) |
| Process boundaries and credentials | [Architecture](../ARCHITECTURE.md) |
| Worker and provider integration | [Runtime contract](runtime.md) |
| Compare the built-in resolver with native CoreDNS | [DNS experiment](coredns.md) |
| Compare resource metrics with upstream Metrics Server | [Metrics Server experiment](metrics-server.md) |
| Run a separately enrolled worker | [Worker enrollment](worker-enrollment.md) |
| Check the v0.9.4 test results and known limits | [Release candidate](candidate.md) |
| Compare Kubernetes v1.37.4 results for Linux workers and Docker Desktop | [Conformance results](../conformance.md) |
| Review the v0.9.4 compatibility tests | [Compatibility assessment](compatibility.md) · [Case index](compatibility.csv) |
| Check control-plane memory use and earlier worker tests | [Local test results](preview-review.md) |
| Build and release checks | [Contributing](../CONTRIBUTING.md) |
| Local startup time | [Startup measurements](startup.md) |

## Further reading

- [Kubernetes container images](https://kubernetes.io/docs/concepts/containers/images/)
- [Kubernetes probes](https://kubernetes.io/docs/concepts/workloads/pods/probes/)
- [Docker Engine API](https://docs.docker.com/reference/api/engine/version/v1.47/)
