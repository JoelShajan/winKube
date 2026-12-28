# Startup performance

The v0.6.0 launcher checks the Kubernetes API over mutual TLS. It no longer starts kubectl for each readiness probe. It starts the Docker worker while the default service account is being prepared. If the account is missing, the launcher asks the API to create it. A successful start still requires a ready API, the default account and any requested worker.

## Measurements for v0.5.0 and v0.6.0

These results predate the v0.7.0 network helpers.

Times below are from one Windows x64 development PC. Both builds used Kubernetes v1.37.4. Docker Desktop was already running. The fresh run used an empty database in a new profile. The warm result is the mean of the next three starts after stopping that profile. Each mode also had one call while the cluster was running.

| Mode | Measurement | v0.5.0 | v0.6.0 |
|---|---|---:|---:|
| Control plane | Fresh | 10.323 s | 5.551 s |
| Control plane | Warm | 4.352 s | 4.112 s |
| Control plane | Already running | 213 ms | 47 ms |
| Docker worker | Fresh | 11.856 s | 4.492 s |
| Docker worker | Warm | 5.325 s | 4.151 s |
| Docker worker | Already running | 401 ms | 43 ms |

The clock starts before the launcher process starts and ends at successful return from `up`. The test excludes installation, profile creation, image pulls and application readiness. A fresh profile is not a cold boot of Windows. File caches and background load vary between runs. The Docker warm starts took 3.972–4.356 seconds.
