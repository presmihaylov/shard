`make build-shard-vz-shim` puts `shard-vz-shim` here, and `pkg/vzshim` embeds this directory into
the daemon. `make build-shard-vz-init` puts the guest `shard-init` here too, for the same embed. Git
ignores both binaries, and `make clean` removes them. `vzshim.Install`, which the vz provider
calls before its first boot (SHARD-218), writes the shim to the shard root and ad-hoc signs
it there with `entitlements.plist` (`docs/macos-signing.md`). The shim itself imports `pkg/vz` and
never this package, so a rebuild never embeds the previous build.
