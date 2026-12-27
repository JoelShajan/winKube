# winKube documentation

winKube runs a Kubernetes control plane directly on Windows. Use it to test manifests and inspect Kubernetes resources. Attach the Docker worker to run Linux containers.

| Task | Guide |
|---|---|
| Install winKube and connect kubectl | [Quick start](quick-start.md) |
| Run a web server and forward two ports | [Deploy an application](workloads.md#deploy-an-application) |
| Share files in a Pod and keep data across restarts | [Multi-container Pods and storage](pods.md) |
| Connect Pods by Service name | [Networking and DNS](networking.md) |
| Compare published Linux measurements | [Linux reference data](linux-baseline.md) |
| Run a task that exits | [Run a Job](workloads.md#run-a-job) |
| Check startup measurements | [Startup performance](startup.md) |
| Review permissions and local data handling | [Lab security](security.md) |
| Implement a runtime provider | [Runtime contract](runtime.md) |
| Diagnose a startup or workload failure | [Troubleshooting](troubleshooting.md) |

The [web Deployment](examples/web.yaml) and [batch Job](examples/job.yaml) use standard Kubernetes manifests. Run them in a local lab. Use only trusted images and test data.

For build instructions, see [Contributing](../CONTRIBUTING.md). For component boundaries, see [Architecture](../ARCHITECTURE.md).

## Further reading

- [Kubernetes container images](https://kubernetes.io/docs/concepts/containers/images/)
- [Kubernetes probes](https://kubernetes.io/docs/concepts/workloads/pods/probes/)
- [Docker Engine API](https://docs.docker.com/reference/api/engine/version/v1.47/)
