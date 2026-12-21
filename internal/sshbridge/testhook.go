package sshbridge

// SetSSHConfigForTest makes every ssh argv built here (masters, ExecArgv,
// -O operations) start with -F path, so tests in other packages never
// read the user's ssh_config. Call the returned function (usually via
// t.Cleanup) to restore the default. Production code must not call it.
func SetSSHConfigForTest(path string) (restore func()) {
	old := sshConfigFile
	sshConfigFile = path
	return func() { sshConfigFile = old }
}
