#!/usr/bin/env bash
# Prepare a clean Fedora x86_64 guest with a private interface and a separate uplink.
# This example owns containerd, the CNI bridge and the worker network on this guest.
set -euo pipefail
if [[ $EUID != 0 || $(uname -m) != x86_64 || $# != 2 || $1 == "$2" ]]; then
  echo "Usage on a new x86_64 guest: sudo bash prepare-fedora.sh PRIVATE_INTERFACE UPLINK" >&2
  exit 1
fi
case "$(hostname -s)" in
  wk-a) addr=10.152.9.2; other=10.152.9.3; pods=10.244.0.0/24; peer=10.244.1.0/24 ;;
  wk-b) addr=10.152.9.3; other=10.152.9.2; pods=10.244.1.0/24; peer=10.244.0.0/24 ;;
  *) echo 'Set the hostname to wk-a or wk-b first.' >&2; exit 1 ;;
esac
private=$1
uplink=$2
[[ $uplink =~ ^[a-zA-Z0-9._-]+$ && $private =~ ^[a-zA-Z0-9._-]+$ ]]
ip link show dev "$private"
ip link show dev "$uplink"
[[ $(getenforce) == Enforcing ]]
if [[ -e /etc/containerd/config.toml || -e /var/lib/kubelet || -e /etc/winkube || -e /etc/cni/net.d ]] ||
   command -v containerd >/dev/null || ip -o -4 addr show dev "$private" | grep -q inet; then
  echo 'Use a fresh guest with an unused private interface.' >&2
  exit 1
fi
export PATH=/usr/local/sbin:/usr/local/bin:$PATH
tmp=$(mktemp -d)
trap 'rm -f -- "$tmp"/{kubelet,kube-proxy,kubeadm,runc,containerd.tgz,cni.tgz}; rmdir "$tmp"' EXIT
cd "$tmp"
fetch() {
  curl --fail --location --proto '=https' --proto-redir '=https' "$2" -o "$1"
  echo "$3  $1" | sha256sum --check -
}
base=https://dl.k8s.io/release/v1.37.4/bin/linux/amd64
fetch kubelet "$base/kubelet" a5ff029af81e589483737d40bf1e1a755bdee0cc84eebddcb270999cfbe209cf
fetch kube-proxy "$base/kube-proxy" a53368b143e9b5985de14c141f4a0191504111a764118b901aa3a8cc1ff54154
fetch kubeadm "$base/kubeadm" f1f1220ac7efed54cae24a273207986317677c086f45c0ef95e4359b20bd7acd
fetch runc https://github.com/opencontainers/runc/releases/download/v1.6.1/runc.amd64 6365b6142b042ad76e8bee7e9d2e55713f6ff67e7a764590257fc70b1a63fac8
fetch containerd.tgz https://github.com/containerd/containerd/releases/download/v2.4.4/containerd-2.4.4-linux-amd64.tar.gz 303459653ef8ca12ed05e636a7c0e320e5b801d71db10f66cb65e01add55c39b
fetch cni.tgz https://github.com/containernetworking/plugins/releases/download/v1.10.0/cni-plugins-linux-amd64-v1.10.0.tgz ce8603d6a1bd448efba5bd6dc44f38dce349f821aa57e1bb354b52628ebf1853
install -d /usr/local/bin /usr/local/sbin /opt/cni/bin /etc/containerd /etc/cni/net.d /var/lib/kubelet
install -m755 kubelet kube-proxy kubeadm /usr/local/bin
install -m755 runc /usr/local/sbin
tar -xzf containerd.tgz -C /usr/local
tar -xzf cni.tgz -C /opt/cni/bin
restorecon -R /usr/local/bin /usr/local/sbin /opt/cni /var/lib/kubelet
containerd config default | sed 's/enable_selinux = false/enable_selinux = true/;s/SystemdCgroup = false/SystemdCgroup = true/' >/etc/containerd/config.toml
grep 'enable_selinux = true' /etc/containerd/config.toml
grep 'SystemdCgroup = true' /etc/containerd/config.toml
nmcli con add type ethernet con-name winkube-private ifname "$private" ipv4.method manual \
  ipv4.addresses "$addr/24" ipv4.never-default yes ipv4.routes "$peer $other" ipv6.method disabled
nmcli con up winkube-private
cat >/etc/cni/net.d/10-bridge.conflist <<EOF
{
  "cniVersion":"1.0.0","name":"wk-pods",
  "plugins":[
    {"type":"bridge","bridge":"cni0","isDefaultGateway":true,"isGateway":true,
     "hairpinMode":true,"ipMasq":false,
     "ipam":{"type":"host-local","ranges":[[{"subnet":"$pods"}]],"routes":[{"dst":"0.0.0.0/0"}]}},
    {"type":"portmap","capabilities":{"portMappings":true},"backend":"nftables"}
  ]
}
EOF
cat >/etc/systemd/system/winkube-runtime.service <<EOF
[Unit]
Description=Dedicated Linux worker runtime
After=network-online.target
Wants=network-online.target
Before=winkube-kubelet.service winkube-proxy.service
[Service]
Type=notify
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin
ExecStartPre=modprobe overlay
ExecStartPre=modprobe br_netfilter
ExecStartPre=modprobe nf_conntrack
ExecStartPre=sysctl -w net.ipv4.ip_forward=1
ExecStartPre=nft -f /etc/containerd/winkube.nft
ExecStart=/usr/local/bin/containerd
Delegate=yes
KillMode=process
[Install]
WantedBy=multi-user.target
EOF
cat >/etc/containerd/winkube.nft <<EOF
add table ip winkube_guest
flush table ip winkube_guest
add chain ip winkube_guest postrouting { type nat hook postrouting priority srcnat; policy accept; }
add rule ip winkube_guest postrouting ip saddr $pods oifname "$uplink" masquerade
EOF
systemctl daemon-reload
systemctl enable --now winkube-runtime.service
kubeadm init phase addon coredns --print-manifest --service-cidr=10.152.8.0/24 --kubernetes-version=v1.37.4 >/etc/containerd/coredns.yaml
