module github.com/presmihaylov/shard

go 1.26.12

// The website's node_modules may ship .go files, and ./... must never walk them.
ignore ./website

require (
	github.com/Code-Hex/vz/v3 v3.7.1
	github.com/Microsoft/hcsshim v0.15.0
	github.com/coder/websocket v1.8.17
	github.com/containerd/containerd/v2 v2.4.4
	github.com/danielgtaylor/huma/v2 v2.41.0
	github.com/golang-jwt/jwt/v5 v5.4.0
	github.com/google/go-containerregistry v0.22.1
	github.com/google/nftables v0.3.0
	github.com/klauspost/compress v1.21.0
	github.com/mdlayher/netlink v1.11.2
	github.com/moby/profiles/apparmor v0.3.1
	github.com/moby/profiles/seccomp v0.3.0
	github.com/opencontainers/runtime-spec v1.3.0
	github.com/pkg/sftp v1.13.13
	golang.org/x/crypto v0.61.0
	golang.org/x/net v0.65.0
	golang.org/x/sys v0.51.0
	golang.org/x/time v0.16.0
	gvisor.dev/gvisor v0.0.0-20260919055340-501da953ee38
)

require (
	github.com/Code-Hex/go-infinity-channel v1.0.0 // indirect
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/containerd/cgroups/v3 v3.1.3 // indirect
	github.com/containerd/continuity v0.5.0 // indirect
	github.com/containerd/log v0.2.0 // indirect
	github.com/docker/cli v29.7.2+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.3 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/kr/fs v0.1.0 // indirect
	github.com/mdlayher/socket v0.6.0 // indirect
	github.com/moby/sys/userns v0.2.1 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/sirupsen/logrus v1.10.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/sdk v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	golang.org/x/exp v0.0.0-20250711185948-6ae5c78190dc // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	gotest.tools/v3 v3.5.2 // indirect
)

// Upstream closes each vsock fd twice; third_party/vz/UPSTREAM names the patch (SHARD-462).
replace github.com/Code-Hex/vz/v3 => ./third_party/vz

// Upstream bounds a channel by bytes but not by memory; third_party/crypto/UPSTREAM names the patch.
replace golang.org/x/crypto => ./third_party/crypto
