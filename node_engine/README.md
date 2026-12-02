# NodeEngine

The node engine is the core of the Oakestra worker node.

## Build the NodeEngine

Move to the build directory and run `./build.sh` and then `./install.sh $(dpkg --print-architecture)`.

## Use the NodeEngine

You can start the node engine using the `sudo NodeEngine` command.

**N.B.** If you wish to start the NodeEngine standalone, without network component ([NetManager](../net_manager/README.md)), first run `sudo NodeEngine config network off` to shut down overlay network mode.

`NodeEngine -h` gives you the list of available startup options.

```
Start a New Oakestra Worker Node

Usage:
  NodeEngine [flags]
  NodeEngine [command]

Available Commands:
  config      configure the node engine
  help        Help about any command
  logs        tail check node engine logs
  status      check status of node engine
  stop        stops the NodeEngine (and NetManager if configured)
  version     Print the version number of NodeEngine

Flags:
  -c, --certFile string         Path to certificate for TLS support
  -a, --clusterAddr string      Address of the cluster orchestrator without port (default "localhost")
  -p, --clusterPort int         Port of the cluster orchestrator (default 10100)
  -d, --detatch                 Run the NodeEngine in the background (daemon mode)
      --flops-learner           Enables the ML-data-server sidecar for data collection for FLOps learners.
  -h, --help                    help for NodeEngine
      --image-builder           Checks if the host has QEMU (apt's qemu-user-static) installed for building multi-platform images.
  -k, --keyFile string          Path to key for TLS support
  -l, --logs string             Directory for application's logs (default "/tmp")
  -o, --overlayNetwork string   Options: default,disabled,custom:<path>. <path> points to the overlay component socket. (default "default")

Use "NodeEngine [command] --help" for more information about a command.
```

## Experimental CNI networking for containers

On a worker using NetManager's Unix socket, build and install the plugin
manually from the repository root:

```sh
(cd net_manager && go build -o /tmp/oakestra-cni ./cmd/oakestra-cni)
sudo install -D -m 0755 /tmp/oakestra-cni /opt/cni/bin/oakestra-cni
```

Run `sudo systemctl edit nodeengine` and add this drop-in to enable the daemon's
`--cni` flag:

```ini
[Service]
ExecStart=
ExecStart=/bin/nodeengined --cni
```

Run `sudo systemctl restart nodeengine` to apply it. To return to legacy
networking, remove these two `ExecStart` lines from the drop-in and restart
again.

NodeEngine uses the configured NetManager socket and does not fall back to
legacy container networking if CNI fails. Unikernels and VMs are unaffected.

## How to configure additional OCI runtimes

Containerd (the default NodeEngine container runtime) allows any OCI-compliant runtime to be used as a plugin. This means that you can use any OCI-compliant runtime with Oakestra, including:

- runc
- runsc
- runu

and many more. The default container runtime is runc.

To configure a new OCI runtime, you need to edit the containerd configuration file. The default location for this file is `/etc/containerd/config.toml`.

### Example configuration file for runsc secure containerd runtime (aka gVisor)

1. Add the following configuration in your containerd configuration file `/etc/containerd/config.toml`:

```toml
[plugins.cri.containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
[plugins.cri.containerd.runtimes.runsc.options]
  TypeUrl = "io.containerd.runsc.v1.options"
  ConfigPath = "/etc/containerd/runsc.toml"
```

2. Install gVisor on your system as usual following the [gVisor installation instructions](https://gvisor.dev/docs/user_guide/install/).

3. Restart the Oakestra node engine. You will notice how the new runtime is automatically detected and available for your applications.
