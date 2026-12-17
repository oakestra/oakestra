#!/usr/bin/env bash

#Oakestra version?
if [ -z "$OAKESTRA_VERSION" ]; then
    OAKESTRA_VERSION='main'
fi

#Check if argument stop is passed, if yes, stop the cluster and exit
if [ "$1" == "stop" ]; then
    echo Stopping Oakestra Cluster Orchestrator...
    docker compose -f ~/.oakestra/cluster_orchestrator/cluster-orchestrator.yml down 
    exit 0
fi

echo 🌳 Running Oakestra Cluster 

# Function to check if OAKESTRA_VERSION is a tag (alpha-vX.Y.Z or vX.Y.Z)
is_tag() {
    if [[ "$1" =~ ^(alpha-)?v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        return 0
    else
        return 1
    fi
}

die() {
    if [[ $# -eq 1 ]]; then
	echo "❌❌❌ $1" >&2
    else
	echo "❌❌❌ A command failed to execute correcty. Exiting." >&2
    fi
    exit 1
}

if [ ! -z "$CLUSTER_LOCATION" ]; then
    cluster_location=$CLUSTER_LOCATION
fi

if [ ! -z "$CLUSTER_NAME" ]; then
    cluster_name=$CLUSTER_NAME
fi

if [ ! -z "$CLUSTER_ADDRESS" ]; then
    cluster_address=$CLUSTER_ADDRESS
fi

# Resolve the default outbound IP for this host so we can suggest it as the
# cluster address. This is the IP the root orchestrator will use to reach
# this cluster_manager — it must be routable from the root.
detect_default_ip() {
    case "$(uname)" in
        Darwin)
            local iface
            iface=$(route -n get default 2>/dev/null | awk '/interface: / {print $2}')
            if [ -n "$iface" ]; then
                ipconfig getifaddr "$iface" 2>/dev/null
            fi
            ;;
        Linux)
            ip route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}'
            ;;
    esac
}

# Check if docker and docker compose installed 
if [ ! -x "$(command -v docker)" ]; then
  die "Docker is not installed. Please refer to the official Docker documentation for installation instructions specific to your OS: https://docs.docker.com/engine/install/"
fi
echo Checking docker compose version
sudo docker compose version
if [ $? -ne 0 ]; then
    current_os=$(uname)
    if [ "$current_os" = "Darwin" ]; then
        die "Docker compose v2 or higher is required. Please refer to the official Docker documentation for installation instructions specific to your OS: https://docs.docker.com/compose/migrate/"
    else
        echo "Installing Docker Compose plugin"
        if [ ! -x "$(command -v apt-get)" ]; then
            sudo apt-get update
            sudo apt-get install docker-compose-plugin
        fi
        if [ ! -x "$(command -v yum)" ]; then
            sudo yum update
            sudo yum install docker-compose-plugin
        fi
    fi
fi

if [ -z "$cluster_location" ]; then

    # Installs jq if not present
    if [ ! -x "$(command -v jq)" ]; then
        echo "jq is not installed. Installing..."
        # Detect OS
        if [ "$(uname)" = "Darwin" ]; then
            # Install jq on macOS using Homebrew
            if ! command -v brew &> /dev/null; then
                die "Homebrew is not installed. Please install Homebrew and re-run the script."
            fi
            brew install jq
        else
            # Install jq on Ubuntu/Debian based systems using apt
            sudo apt update && sudo apt install -y jq
        fi
        echo "jq installation complete."
    else
        echo "jq is already installed."
    fi
    if [ $? -ne 0 ]; then
        die "Failed to install jq. Please install it manually."
    fi

    # Fetch a URL with retries. Many users have hit transient failures from
    # api.ipify.org / ipinfo.io (TLS hiccup, DNS blip, rate limit) where a
    # second run "magically" works — retrying inside the script avoids that
    # whole class of flake. Prints the body on success, empty on failure.
    fetch_with_retry() {
        local url="$1"
        local attempts=4
        local delay=2
        local i
        for i in $(seq 1 $attempts); do
            local out
            out=$(curl -sLf --connect-timeout 5 --max-time 10 "$url") && {
                printf '%s' "$out"
                return 0
            }
            [ "$i" -lt "$attempts" ] && sleep "$delay"
            delay=$((delay * 2))
        done
        return 1
    }

    PUBLIC_IP=$(fetch_with_retry "https://api.ipify.org") || PUBLIC_IP=""
    if [ -n "$PUBLIC_IP" ]; then
        ipLocation=$(fetch_with_retry "https://ipinfo.io/$PUBLIC_IP/json") || ipLocation=""
    fi

    if [ -n "$ipLocation" ]; then
        latitude=$(echo "$ipLocation" | jq -r '.loc | split(",") | .[0]')
        longitude=$(echo "$ipLocation" | jq -r '.loc | split(",") | .[1]')
        if [ -n "$latitude" ] && [ "$latitude" != "null" ]; then
            cluster_location=$(echo $latitude,$longitude,1000)
            export CLUSTER_LOCATION=$cluster_location
        fi
    fi

    if [ -z "$CLUSTER_LOCATION" ]; then
        echo "⚠️  Could not auto-detect cluster location from public IP geolocation services."
        echo "    You will be asked to enter it manually below."
    fi
fi

if [ -z "$cluster_address" ]; then
    cluster_address=$(detect_default_ip)
fi

echo Leave a field empty to keep the current value
echo "Enter Cluster Name (current: $cluster_name): "
read cluster_name_input < /dev/tty
echo "Enter Cluster Location (current: $cluster_location): "
read cluster_location_input < /dev/tty
echo "Enter Cluster Address — IP/hostname the root can reach this cluster on (current: $cluster_address): "
read cluster_address_input < /dev/tty
echo "Enter Root Orchestrator URL (current: $SYSTEM_MANAGER_URL): "
read system_manager_url_input < /dev/tty

if [ ! -z "$cluster_name_input" ]; then
    echo 🛠️ Setting new cluster name
    export CLUSTER_NAME=$cluster_name_input
fi

if [ ! -z "$cluster_location_input" ]; then
    echo 🛠️ Setting new cluster location
    export CLUSTER_LOCATION=$cluster_location_input
fi

if [ ! -z "$cluster_address_input" ]; then
    echo 🛠️ Setting new cluster address
    export CLUSTER_ADDRESS=$cluster_address_input
elif [ ! -z "$cluster_address" ]; then
    export CLUSTER_ADDRESS=$cluster_address
fi

if [ ! -z "$system_manager_url_input" ]; then
    echo 🛠️ Setting new root url
    export SYSTEM_MANAGER_URL=$system_manager_url_input
fi

if [ -z "$CLUSTER_NAME" ]; then
    die "Cluster Name is required"
fi

if [ -z "$CLUSTER_LOCATION" ]; then
    die "Cluster Location is required"
fi

if [ -z "$CLUSTER_ADDRESS" ]; then
    die "Cluster Address is required and could not be auto-detected"
fi

if [ -z "$SYSTEM_MANAGER_URL" ]; then
    die "Root Orchestrator URL is required"
fi

rm -rf ~/.oakestra/cluster_orchestrator 2> /dev/null
mkdir -p ~/.oakestra/cluster_orchestrator 2> /dev/null

CURRENT_DIR=$(pwd)
cd ~/.oakestra/cluster_orchestrator 2> /dev/null

curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/$OAKESTRA_VERSION/scripts/utils/downloadConfigFiles.sh > downloadConfigFiles.sh
curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/$OAKESTRA_VERSION/cluster_orchestrator/docker-compose.yml > cluster-orchestrator.yml
curl -sfL https://raw.githubusercontent.com/oakestra/oakestra/$OAKESTRA_VERSION/cluster_orchestrator/override-images-only.yml > override-cluster-images-only.yml

chmod +x downloadConfigFiles.sh
./downloadConfigFiles.sh cluster_orchestrator $OAKESTRA_VERSION || exit 1

#If additional override files provided, download them
OAK_OVERRIDES=''

if [ ! -z "$OVERRIDE_FILES" ]; then
    IFS=, 
    # Split the string into an array using read -r -a
    for element in $OVERRIDE_FILES
    do
        echo "Download override: $element"
        wget -c https://raw.githubusercontent.com/oakestra/oakestra/$OAKESTRA_VERSION/cluster_orchestrator/$element 2> /dev/null
        ret=$?
        OAK_OVERRIDES="${OAK_OVERRIDES}-f ${element} " 
    done
    IFS= 
    if [[ $ret -ne 0 ]]; then
        die "Failed to retrieve the override."
    fi
fi

# Handle OAKESTRA_VERSION if set
BUILD_FLAG=''
COMPOSE_FILE='cluster-orchestrator.yml'
if [ ! -z "$OAKESTRA_VERSION" ]; then
    if is_tag "$OAKESTRA_VERSION"; then
        echo "🏷️  Using tag: $OAKESTRA_VERSION"
        # Update the override-cluster-images-only.yml with specific tag
        cp override-cluster-images-only.yml override-cluster-images-only.yml.bak
        sed "s/:latest/:$OAKESTRA_VERSION/g" override-cluster-images-only.yml.bak > override-cluster-images-only.yml
        rm override-cluster-images-only.yml.bak
        OAK_OVERRIDES="${OAK_OVERRIDES}-f override-cluster-images-only.yml "  
    else
        echo "🌿 Using branch: $OAKESTRA_VERSION"
        # if main branch, use latest images, if not main branch, build from source
        if [ "$OAKESTRA_VERSION" != "main" ]; then
            # Check remove / scripts from CURRENT_DIR if present to get to repo root
            cd $CURRENT_DIR
            if [[ "$CURRENT_DIR" == *"/scripts" ]]; then
                cd ..
            fi
            echo "🛠️ Non-main branch specified without a tag. Building from version."
            if ! git checkout $OAKESTRA_VERSION &> /dev/null; then
                die "Failed to checkout branch $OAKESTRA_VERSION."
            fi

            cd cluster_orchestrator
            echo "📦 Building images from source..."
            BUILD_FLAG=' --build'
            COMPOSE_FILE='docker-compose.yml'
        else
            OAK_OVERRIDES="${OAK_OVERRIDES}-f override-cluster-images-only.yml "
            echo "🌿 Using main branch, pulling latest images from Docker Hub."
        fi
    fi
fi

if sudo docker ps -a | grep oakestra/cluster >/dev/null 2>&1; then
    echo 🚨 Detected some Oakestra cluster containers already running. It is recommended to stop them before starting a new cluster.
    echo Do you wish to continue anyway? \(y/n\)
    read answer < /dev/tty
    if [ "$answer" != "y" ]; then
      echo Exiting without starting Oakestra Cluster.
      exit 0
    fi
fi

# Generate desired state before startup, using the same project and overrides.
if [[ ",${OVERRIDE_FILES:-}," != *override-no-observe* ]]; then
    monitoring_services=$(eval "sudo -E docker compose -f ${COMPOSE_FILE} ${OAK_OVERRIDES} config --services") || {
        echo "Error: failed to resolve Compose services; startup cancelled."
        exit 1
    }
    if printf '%s\n' "$monitoring_services" | grep -Fxq docker_state_exporter; then
        inventory_generator=./generateContainerInventory.py
        if [ -f ../scripts/utils/generateContainerInventory.py ]; then
            inventory_generator=../scripts/utils/generateContainerInventory.py
        fi
        if [ ! -f "$inventory_generator" ]; then
            echo "Error: container monitoring requires generateContainerInventory.py; download matching configuration files."
            exit 1
        fi
        if ! (set -o pipefail
            eval "sudo -E docker compose -f ${COMPOSE_FILE} ${OAK_OVERRIDES} config --format json" |
                python3 "$inventory_generator" --output config/container-inventory/containers.prom
        ); then
            echo "Error: failed to generate the expected-container inventory; startup cancelled."
            exit 1
        fi
    else
        echo "Warning: this deployment has no container lifecycle monitoring; skipping inventory generation."
    fi
fi

# When override-gateway.yml is in use, cluster↔root and worker↔cluster traffic is mTLS.
# The cert bundle is either pre-provisioned or bootstrapped automatically with a
# one-time registration token (CLUSTER_REGISTRATION_TOKEN, minted at the root via
# POST /api/tokens/cluster):
#   ca.crt           — root CA (trust anchor for both directions)
#   cluster.crt/key  — cluster client identity (signed by root CA)
#   cluster_ca.crt   — cluster intermediate CA cert (signed by root CA)
#   cluster_ca.key   — cluster intermediate CA private key (signs worker certs)
if [[ "$OVERRIDE_FILES" == *"override-gateway.yml"* ]]; then
    CERT_DIR="${CLUSTER_CERT_PATH:-config/certs}"

    certs_present=true
    for f in ca.crt cluster.crt cluster.key cluster_ca.crt cluster_ca.key; do
        if [ ! -f "$CERT_DIR/$f" ]; then
            certs_present=false
        fi
    done
    if [ "$certs_present" = true ]; then
        for f in cluster.key cluster_ca.key; do
            perms=$(stat -c '%a' "$CERT_DIR/$f" 2>/dev/null || stat -f '%A' "$CERT_DIR/$f")
            if [ "$perms" != "600" ] && [ "$perms" != "400" ]; then
                echo "⚠️  $CERT_DIR/$f has permissions $perms (recommend 600)"
            fi
        done
    elif [ -z "$CLUSTER_REGISTRATION_TOKEN" ]; then
        echo ❌❌❌ Cluster certificate bundle not found and CLUSTER_REGISTRATION_TOKEN is not set.
        echo "    Either provision the certs into $CERT_DIR/ manually, or mint a"
        echo "    one-time token at the root (POST /api/tokens/cluster) and re-run with:"
        echo "    CLUSTER_REGISTRATION_TOKEN=<token> $0"
        exit 1
    else
        echo 🔑 Bootstrapping cluster certificates with the provided registration token...
    fi
    # The cluster gateway's public-facing TLS cert is a separate certificate
    # system from the internal mTLS CA and must be provided (BYO) — there is no
    # auto-generated fallback.
    for f in public/fullchain.pem public/privkey.pem; do
        if [ ! -f "$CERT_DIR/$f" ]; then
            echo ❌❌❌ Missing BYO public gateway certificate: "$CERT_DIR/$f"
            echo "    Provide a publicly trusted cert (e.g. Let's Encrypt) as"
            echo "    $CERT_DIR/public/fullchain.pem and privkey.pem."
            echo "    If it is privately issued, also set ROOT_GATEWAY_TRUST to the CA bundle as a path"
            echo "    inside the containers, e.g. /certs/<file> (put the file in $CERT_DIR)."
            exit 1
        fi
    done
    if [ ! -z "$CLUSTER_CERT_PATH" ]; then
        export CLUSTER_CERT_PATH
    fi
    export CLUSTER_REGISTRATION_TOKEN
    export ROOT_GATEWAY_TRUST
fi

command_exec="sudo -E docker compose -f ${COMPOSE_FILE} ${OAK_OVERRIDES} up ${BUILD_FLAG} -d"
echo executing "$command_exec"

eval "$command_exec"

echo 
echo 🌳 Oakestra Cluster Orchestrator is now starting up...
echo
echo 🖥️ Oakestra dashboard available at http://$SYSTEM_MANAGER_URL
echo 📊 Root Grafana dashboard available at http://$SYSTEM_MANAGER_URL:3000
echo 📊 Cluster Grafana dashboard available at http://$SYSTEM_MANAGER_URL:3001
echo 📈 You can access the APIs at http://$SYSTEM_MANAGER_URL:10000/api/docs
echo 🪫 You can turn off the cluster using: \$ docker compose -f ~/.oakestra/cluster_orchestrator/cluster-orchestrator.yml down
