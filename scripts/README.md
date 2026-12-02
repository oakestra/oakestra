# Quick Startup Scripts

## Start Oakestra 1DOC 

This script can be used to quickly setup a 1-DOC cluster

- (optional) setup a repository branch e.g., `export OAKESTRA_VERSION=develop`, default branch is `main`. If using main or without setting it, the script uses the default release images. If using a tag format (alpha-vX.Y.Z or vX.Y.Z), the script will use images with that tag. If using a branch name and running from the repository directory, the script will build images from source. Default: uses latest images.
- (optional) setup comma-separated list of custom override files for docker compose e.g., `export OVERRIDE_FILES=override-custom.yaml`
- Download setup and startup the 1-DOC cluster managers simply running:
```
curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/develop/scripts/StartOakestraFull.sh | sh - 
```

## Start Oakestra Root Standalone

This script can be used to quickly setup a full Root Orchestrator

- (optional) setup a specific version e.g., `export OAKESTRA_VERSION=alpha-v0.4.411` for a specific tag, or `export OAKESTRA_VERSION=develop` for a branch name. If using a tag format (alpha-vX.Y.Z or vX.Y.Z), the script will use images with that tag. If using a branch name and running from the repository directory, the script will build images from source. Default: uses latest images.
- (optional) setup comma-separated list of custom override files for docker compose e.g., `export OVERRIDE_FILES=override-custom.yaml`
- Download setup and startup the root orchestrator simply running:
```
curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/develop/scripts/StartOakestraRoot.sh | sh - 
```

## Start Oakestra Cluster

If you already have a 1-DOC setup or a standalone Root orchestrator you can use the following script to setup a new cluster on a machine that yet does not have a cluster orchestrator:

- (optional) setup a specific version e.g., `export OAKESTRA_VERSION=alpha-v0.4.411` for a specific tag, or `export OAKESTRA_VERSION=develop` for a branch name. If using a tag format (alpha-vX.Y.Z or vX.Y.Z), the script will use images with that tag. If using a branch name and running from the repository directory, the script will build images from source. Default: uses latest images.
- (optional) setup comma-separated list of custom override files for docker compose e.g., `export OVERRIDE_FILES=override-custom.yaml`
- (optional) setup a custom cluster location e.g., `export CLUSTER_LOCATION=<latitude>,<longitude>,<radius>`, default location is automatically inferred from the public IP address of the machine. 
- Choose a cluster name: 
`export CLUSTER_NAME=my_awesome_cluster`
- Set the URL or IP of the root orchestrator:
`export SYSTEM_MANAGER_URL=<url or ip>`
- Startup the cluster orchestrator with:
```
curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/develop/scripts/StartOakestraCluster.sh | sh - 
```

## Install Worker and Node Engine
- (optional) select a version with `OAKESTRA_VERSION`: `alpha` for the latest alpha release, a tag such as `alpha-v0.4.203` or `v0.4.401` for that release, or a branch name such as `develop` to build that branch from source. Default value: latest stable release.
- A branch is built from your clone of the repository, so run the script from inside it (`./scripts/InstallOakestraWorker.sh`) and have Go installed. If the branch is not the one checked out, the script asks whether to switch to it or to build the current branch; set `OAKESTRA_SWITCH_BRANCH=yes` or `OAKESTRA_SWITCH_BRANCH=no` to answer in advance.
- Install the binaries using
```
curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/develop/scripts/InstallOakestraWorker.sh | sh - 
```
- Run the binaries as usual