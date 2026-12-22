//go:build !linux

package oops

func vaultPresent() bool    { return false }
func vaultTakesParts() bool { return true }
func vaultSeal(*Meta)       {}
func vaultJournal(string)   {}
func vaultCmd([]string) error {
	return fail("unsupported", "the vault needs Linux with systemd for now", "use a normal backup as well")
}

type RecoverResult struct{}

func doRecover() (any, error) {
	return nil, fail("unsupported", "the vault needs Linux with systemd for now", "")
}
