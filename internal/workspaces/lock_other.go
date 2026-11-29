//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly || windows)

package workspaces

// lockFile is a no-op on platforms without a lock primitive wired up here.
// Access is still serialized within one process by Store's mutex, but not
// across processes.
func lockFile(string) (func(), error) {
	return func() {}, nil
}
