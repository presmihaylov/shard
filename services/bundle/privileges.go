package bundle

// ClearNoNewPrivileges drops the noNewPrivileges a bundle from an earlier release holds, so its next create lets sudo gain; it writes, and marks the bundle changed, only then.
func (b Bundle) ClearNoNewPrivileges() error {
	spec, err := b.readSpec()
	if err != nil {
		return err
	}
	if !spec.Process.NoNewPrivileges {
		return nil
	}
	spec.Process.NoNewPrivileges = false

	return b.writeSpec(spec)
}
