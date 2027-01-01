"""Install a single worker on a dedicated systemd host over pinned SSH."""
import base64
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import sys


def run(*args):
    subprocess.run(args, check=True)


def install(data):
    os.umask(0o077)
    root = Path("/etc/winkube")
    units = Path("/etc/systemd/system")
    services = ["winkube-kubelet.service", "winkube-proxy.service"]
    if socket.gethostname().split(".")[0] != data["name"]:
        raise SystemExit("Set the Linux hostname to the inventory name before joining")
    with socket.socket() as probe:
        probe.bind((data["address"], 0))
    if not Path(data["runtime"].removeprefix("unix://")).is_socket():
        raise SystemExit("Start the configured CRI service before joining")
    for executable in ("kubelet", "kube-proxy"):
        if not os.access("/usr/local/bin/" + executable, os.X_OK):
            raise SystemExit("Install " + executable + " in /usr/local/bin")
    if root.is_symlink() or (root.exists() and not (root / "managed").is_file()):
        raise SystemExit("Refusing to replace an unmanaged /etc/winkube")
    # The original public CA remains the owner across an offline renewal.
    if root.exists():
        owner = root / "owner.crt"
        if not owner.is_file():
            owner = root / "ca.crt"
        if owner.read_bytes() != base64.b64decode(data["files"]["owner.crt"], validate=True):
            raise SystemExit("The host belongs to another cluster")
    for unit in services:
        path = units / unit
        if path.is_symlink() or (path.exists() and not path.read_text().startswith("# winKube\n")):
            raise SystemExit("Refusing to replace " + str(path))
    helper = Path("/usr/local/bin/winkube-netd")
    if data["gateway"] and (helper.is_symlink() or (helper.exists() and not root.exists())):
        raise SystemExit("Refusing to replace an unmanaged Linux network helper")
    if root.exists():
        run("systemctl", "stop", *services)
    root.mkdir(exist_ok=True)
    (root / "managed").touch()
    for name, contents in data["files"].items():
        (root / name).write_bytes(base64.b64decode(contents, validate=True))
    if data["gateway"]:
        with tempfile.NamedTemporaryFile(dir=helper.parent, delete=False) as output:
            output.write(base64.b64decode(data["gateway"], validate=True))
        os.chmod(output.name, 0o755)
        os.replace(output.name, helper)
        if shutil.which("restorecon"):
            run("restorecon", str(helper))

    config = {
        "apiVersion": "kubelet.config.k8s.io/v1beta1", "kind": "KubeletConfiguration",
        "address": data["address"], "clusterDomain": "cluster.local", "clusterDNS": [data["dns"]],
        "cgroupDriver": "systemd", "containerRuntimeEndpoint": data["runtime"],
        "tlsCertFile": str(root / "server.crt"), "tlsPrivateKeyFile": str(root / "server.key"),
        "authentication": {"anonymous": {"enabled": False}, "webhook": {"enabled": True},
                           "x509": {"clientCAFile": str(root / "kubelet-clients.crt")}},
        "authorization": {"mode": "Webhook"},
    }
    if Path("/run/systemd/resolve/resolv.conf").is_file():
        config["resolvConf"] = "/run/systemd/resolve/resolv.conf"
    (root / "kubelet.json").write_text(json.dumps(config))
    address = data["address"]
    node = data["name"]
    commands = [
        f"kubelet --node-ip={address} --hostname-override={node} "
        f"--kubeconfig={root}/kubelet.conf --config={root}/kubelet.json",
        f"kube-proxy --kubeconfig={root}/proxy.conf --proxy-mode=nftables "
        f"--hostname-override={node} --bind-address={address} --cluster-cidr={data['pods']}",
    ]
    for service, command in zip(services, commands):
        (units / service).write_text(f"""# winKube
[Unit]
Wants=network-online.target
After=network-online.target
[Service]
ExecStart=/usr/local/bin/{command}
Delegate=yes
Restart=on-failure
[Install]
WantedBy=multi-user.target
""")
    run("systemctl", "daemon-reload")
    run("systemctl", "enable", "--now", *services)


if __name__ == "__main__":
    install(json.load(sys.stdin))
