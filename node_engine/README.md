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

## Private images: image credential providers

A service that pulls a private image names a registry credential in its SLA with
`image_pull_secret`. The job carries only that reference. Before the pull, the NodeEngine runs
an exec image credential provider (the shape of the kubelet's `CredentialProviderConfig`) and
pulls with the credential it answers. Providers are listed in `/etc/oakestra/conf.json` under
`image_credential_providers`:

```json
"image_credential_providers": [
  {
    "name": "ocm",
    "path": "/usr/local/bin/ocm-agent",
    "args": ["image-credential", "--state-dir", "/etc/oakestra/credentials-manager"],
    "apiVersion": "credentialprovider.oakestra.io/v1",
    "matchImages": ["registry.example.com", "*.registry.example.com:5000/team"]
  }
]
```

Manage them with `NodeEngine config credential-provider` (`add`, `remove`, `list`) and restart
the NodeEngine to apply a change. Arguments for the provider go after `--`, so that its own
flags are not read as NodeEngine flags. For the
[Oakestra Credentials Manager](https://github.com/robertjndw/oakestra-credentials-manager) provider:

```sh
sudo NodeEngine config credential-provider add ocm /usr/local/bin/ocm-agent \
  --match-image registry.example.com \
  -- image-credential --state-dir /etc/oakestra/credentials-manager
```

- `--match-image` (repeatable, required) uses the kubelet's rules: globs per dot-separated part
  of the host (`*.example.com` matches `a.example.com`, not `a.b.example.com`), an exact port,
  and an optional path prefix. Images without a host count as `docker.io/library/...`. The first
  configured provider that matches is asked.
- `--api-version` is `credentialprovider.oakestra.io/v1` (default; sends the image, job name,
  instance and worker id, and accepts a short-lived registry token) or
  `credentialprovider.kubelet.k8s.io/v1` (sends only the image and accepts a username and
  password, for the kubelet's ECR, Artifact Registry or ACR plugins).

A job with `image_pull_secret` pulls only with the provider's answer: no host docker config and
no anonymous fallback. It fails when no provider matches its image, when the provider exits
non-zero (its stderr line becomes the status detail), returns no credential, or does not answer
within 30 s. Answers are kept in memory for at most their `cacheDuration` and never past a
token's expiry; on a 401 the provider is asked again and the pull retried once. Such a job also
goes to the registry when the image is already on the node, and images it pulls are labelled
`io.oakestra.pulled-with-credential`. A job without `image_pull_secret` never runs a labelled
image from the local store: it pulls it anonymously, which only succeeds if the image is public.
Jobs without `image_pull_secret` otherwise pull as before. Only the containerd runtime supports
`image_pull_secret` so far; the unikernel and crosvm runtimes reject jobs that set it.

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

