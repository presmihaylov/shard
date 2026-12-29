//go:build !linux

package bundle

import "os"

// Off Linux no overlayfs marked a file and no sandbox disk is mounted, so there is nothing to refuse, clear, sync or shift.
func refuseTied(string, []string) error { return nil }

func clearOpaque(*os.Root, string) error { return nil }

func syncDisk(string) error { return nil }

func (b Bundle) unshiftLayer() error { return nil }
