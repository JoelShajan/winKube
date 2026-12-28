# Measure usage and autoscale a Deployment

Start a lab with the Docker worker and connect kubectl as shown in the [quick start](quick-start.md). The worker supplies the Kubernetes resource metrics API. The upstream HorizontalPodAutoscaler controller uses that API to adjust replicas.

```powershell
kubectl top nodes
kubectl top pods -A
kubectl top pods --containers
```

Allow about 10 seconds for a new container to produce two readings. CPU is the average over the sample window. Memory is the estimated working set. Each local node reports the sum of its assigned application containers. Windows processes, the shared Docker VM and network helpers are outside that total. Use [winkube resources](scheduling.md) for scheduling reservations.

The collector rejects samples older than 15 seconds or more than one second in the future. CPU and memory timestamps must be within five seconds of each other and advance between readings. The oldest contributing sample determines the reported timestamp. If a running Pod has incomplete readings or a restarting member, the worker withholds the affected totals. Check the runtime clock and wait for two fresh readings before diagnosing an autoscaling failure.

## Scale from one replica to three

Use a lab with at least three free Pod slots, 300m of available CPU and 48 MiB of available memory. Check that the name `wk-scale` is free. Run the commands from the repository root or save [autoscaling.yaml](examples/autoscaling.yaml) and use its local path.

```powershell
kubectl apply -f docs/examples/autoscaling.yaml
kubectl rollout status deployment/wk-scale --timeout=120s
$pod = kubectl get pods -l app=wk-scale -o jsonpath='{.items[0].metadata.name}'
kubectl get hpa wk-scale
```

The container requests 100m of CPU and has a 300m limit. Its HPA targets 50% of the request, or 50m per replica. An initial `<unknown>` target is normal while readings arrive.

Turn on the example's CPU load in the first Pod.

```powershell
kubectl exec $pod -- touch /tmp/load
kubectl wait deployment/wk-scale '--for=jsonpath={.status.readyReplicas}=3' --timeout=150s
kubectl top pods -l app=wk-scale
kubectl describe hpa wk-scale
```

The HPA can take several reconciliation cycles to respond. Check the Deployment for the Ready replica count. The HPA status can lag the Deployment by one cycle.

Remove the load from the original Pod. The example sets the downscale stabilization window to zero to shorten this exercise. Review the [Kubernetes HPA behavior settings](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/) before using that setting elsewhere.

```powershell
kubectl exec $pod -- rm -f /tmp/load
kubectl wait deployment/wk-scale '--for=jsonpath={.status.replicas}=1' --timeout=180s
kubectl get hpa wk-scale
kubectl delete -f docs/examples/autoscaling.yaml
```

## Troubleshooting

- Run `kubectl get apiservice v1.metrics.k8s.io v1beta1.metrics.k8s.io`. The services require an active worker with the resource metrics capability. They should show Available.
- Use `kubectl describe hpa wk-scale` to see missing requests or samples. Set a request for every application container when targeting percentage utilization.
- If a container restarts, wait for two fresh readings. The collector skips incomplete Pods. A missing reading cannot reduce an HPA target to zero.
- The API supplies recent resource usage for CPU and memory. Custom metrics, external metrics and historical storage require other components.
