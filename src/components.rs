//! Launch arguments for native Kubernetes components. Resolve paths relative to
//! the locked lab directory so that instances do not share data or credentials.

/// Loopback API endpoint for the default profile.
pub const API: &str = "https://127.0.0.1:16443";
/// Default ports in API, etcd client and etcd peer order.
pub const PORTS: [u16; 3] = [16443, 12379, 12380];

impl crate::profile::Profile {
    /// Substitutes profile ports into a fixed component argument.
    pub fn render(&self, arg: &str) -> String {
        arg.replace("{api}", &self.api_port.to_string())
            .replace("{etcd}", &self.etcd_port.to_string())
            .replace("{peer}", &self.peer_port.to_string())
    }
}

/// Paths are relative to the cluster's private working directory.
pub struct Component {
    pub name: &'static str,
    pub args: &'static [&'static str],
}

/// Single-member database with separate TLS client and peer listeners.
pub const ETCD: Component = Component {
    name: "etcd",
    args: &[
        "--name=winkube",
        "--data-dir=data",
        "--listen-client-urls=https://127.0.0.1:{etcd}",
        "--advertise-client-urls=https://127.0.0.1:{etcd}",
        "--listen-peer-urls=https://127.0.0.1:{peer}",
        "--initial-advertise-peer-urls=https://127.0.0.1:{peer}",
        "--initial-cluster=winkube=https://127.0.0.1:{peer}",
        "--client-cert-auth",
        "--trusted-ca-file=pki/etcd-ca.crt",
        "--cert-file=pki/etcd.crt",
        "--key-file=pki/etcd.key",
        "--peer-client-cert-auth",
        "--peer-trusted-ca-file=pki/etcd-ca.crt",
        "--peer-cert-file=pki/etcd.crt",
        "--peer-key-file=pki/etcd.key",
    ],
};

/// Authenticated API server for this lab and its local etcd member.
pub const SERVER: Component = Component {
    name: "kube-apiserver",
    args: &[
        "--bind-address=127.0.0.1",
        "--advertise-address=127.0.0.1",
        "--secure-port={api}",
        "--endpoint-reconciler-type=none",
        "--authorization-mode=Node,RBAC",
        "--enable-admission-plugins=NodeRestriction",
        // Neither current provider isolates a privileged workload from the engine.
        "--allow-privileged=false",
        "--anonymous-auth=false",
        "--client-ca-file=pki/ca.crt",
        // Only the dedicated aggregation proxy may forward a user's identity.
        // Keep its CA separate from ordinary API clients and node credentials.
        "--requestheader-client-ca-file=pki/metrics/ca.crt",
        "--requestheader-allowed-names=winkube-metrics-proxy",
        "--requestheader-username-headers=X-Remote-User",
        "--requestheader-group-headers=X-Remote-Group",
        "--requestheader-extra-headers-prefix=X-Remote-Extra-",
        "--proxy-client-cert-file=pki/metrics/proxy.crt",
        "--proxy-client-key-file=pki/metrics/proxy.key",
        "--tls-cert-file=pki/api.crt",
        "--tls-private-key-file=pki/api.key",
        "--service-account-issuer=https://kubernetes.default.svc.cluster.local",
        // Pods reach the public keys through the Service, never host loopback.
        "--service-account-jwks-uri=https://kubernetes.default.svc.cluster.local/openid/v1/jwks",
        "--service-account-key-file=pki/sa.pub",
        "--service-account-signing-key-file=pki/sa.key",
        // Issue short-lived bound credentials without the migration grace period.
        "--service-account-extend-token-expiration=false",
        "--etcd-servers=https://127.0.0.1:{etcd}",
        "--etcd-cafile=pki/etcd-ca.crt",
        "--etcd-certfile=pki/storage.crt",
        "--etcd-keyfile=pki/storage.key",
    ],
};

/// Controller manager with a dedicated API identity.
pub const CONTROLLER: Component = Component {
    name: "kube-controller-manager",
    args: &[
        "--kubeconfig=pki/controller.conf",
        "--leader-elect=false",
        "--secure-port=0",
        "--bind-address=127.0.0.1",
        "--root-ca-file=pki/ca.crt",
        "--service-account-private-key-file=pki/sa.key",
        "--use-service-account-credentials=true",
    ],
};

/// Upstream scheduler for Pods admitted to the lab.
pub const SCHEDULER: Component = Component {
    name: "kube-scheduler",
    args: &[
        "--kubeconfig=pki/scheduler.conf",
        "--leader-elect=false",
        "--secure-port=0",
        "--bind-address=127.0.0.1",
    ],
};

/// Control plane in startup order. Stop components in reverse order.
pub const ALL: [&Component; 4] = [&ETCD, &SERVER, &CONTROLLER, &SCHEDULER];

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pod_discovery_uses_the_issuer_service() {
        let issuer = SERVER
            .args
            .iter()
            .find_map(|arg| arg.strip_prefix("--service-account-issuer="))
            .unwrap();
        assert_eq!(issuer, "https://kubernetes.default.svc.cluster.local");
        let keys = format!("--service-account-jwks-uri={issuer}/openid/v1/jwks");
        assert!(SERVER.args.contains(&keys.as_str()));
        assert!(
            SERVER
                .args
                .contains(&"--service-account-extend-token-expiration=false")
        );
    }

    #[test]
    fn local_bindings_match_preflight() {
        assert!(
            SERVER
                .args
                .contains(&"--enable-admission-plugins=NodeRestriction")
        );
        assert_eq!(API, format!("https://127.0.0.1:{}", PORTS[0]));
        let cfg = crate::profile::Profile::default();
        assert!(
            SERVER
                .args
                .iter()
                .any(|arg| cfg.render(arg) == format!("--secure-port={}", PORTS[0]))
        );
        for component in [&SERVER, &SCHEDULER, &CONTROLLER] {
            assert!(component.args.contains(&"--bind-address=127.0.0.1"));
        }
        for (role, port) in [("client", PORTS[1]), ("peer", PORTS[2])] {
            assert!(
                ETCD.args.iter().any(|arg| cfg.render(arg)
                    == format!("--listen-{role}-urls=https://127.0.0.1:{port}"))
            );
            assert!(
                ETCD.args.contains(
                    &format!(
                        "--{}client-cert-auth",
                        if role == "peer" { "peer-" } else { "" }
                    )
                    .as_str()
                )
            );
        }
    }
}
