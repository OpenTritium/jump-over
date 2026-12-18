set shell := ["bash", "-euo", "pipefail", "-c"]

lint_version := "v2.16.0"
lint := ".tools/bin/golangci-lint"

# List available development commands.
default:
    @just --list

# Install the pinned linter and formatter into the project tool directory.
tools:
    #!/usr/bin/env bash
    set -euo pipefail
    version="{{lint_version}}"
    version="${version#v}"
    if [[ -x "{{lint}}" ]] && "{{lint}}" version | grep -q "version ${version} "; then exit 0; fi
    platform="$(uname -s | tr '[:upper:]' '[:lower:]')"
    case "$(uname -m)" in
      x86_64) arch=amd64 ;;
      aarch64|arm64) arch=arm64 ;;
      *) echo "Unsupported development-tool architecture" >&2; exit 1 ;;
    esac
    archive="golangci-lint-${version}-${platform}-${arch}.tar.gz"
    mkdir -p .tools/bin
    curl -fsSL "https://github.com/golangci/golangci-lint/releases/download/v${version}/${archive}" -o ".tools/${archive}"
    curl -fsSL "https://github.com/golangci/golangci-lint/releases/download/v${version}/golangci-lint-${version}-checksums.txt" -o .tools/checksums.txt
    awk -v name="$archive" '$2 == name' .tools/checksums.txt > .tools/checksum-selected.txt
    if command -v sha256sum >/dev/null; then (cd .tools && sha256sum -c checksum-selected.txt); else (cd .tools && shasum -a 256 -c checksum-selected.txt); fi
    tar -xzf ".tools/${archive}" -C .tools
    install -m 755 ".tools/golangci-lint-${version}-${platform}-${arch}/golangci-lint" "{{lint}}"

# Apply gofumpt and project-aware import formatting.
fmt:
    {{lint}} fmt

# Verify formatting without changing files.
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    status=0
    diff="$({{lint}} fmt --diff --diff-colored=false)" || status=$?
    if [[ -n "$diff" ]]; then printf '%s\n' "$diff"; exit 1; fi
    exit "$status"

# Run correctness, resource-lifetime, and idiomatic Go checks.
lint:
    {{lint}} run

# Run deterministic tests with the race detector.
test:
    go test -race -timeout 45s ./...

# Build a single executable.
build:
    mkdir -p bin
    CGO_ENABLED=0 go build -trimpath -o bin/jump ./cmd/jump

# Install the global CLI into GOBIN or GOPATH/bin.
install:
    CGO_ENABLED=0 go install ./cmd/jump

# Install systemd user units and start the control socket.
units:
    mkdir -p ~/.config/systemd/user
    install -m 644 packaging/systemd/user/jumpover-daemon.socket packaging/systemd/user/jumpover-daemon.service ~/.config/systemd/user/
    systemctl --user daemon-reload
    systemctl --user enable --now jumpover-daemon.socket

# Run the full local verification path.
check: fmt-check lint test build
