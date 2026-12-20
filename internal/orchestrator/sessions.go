package orchestrator

// Session represents one interactive pty session inside the VM: a
// process whose controlling tty is a /dev/pts/N device, as the host
// lists them.
type Session struct {
	PID  int
	Comm string // process name from /proc/<pid>/comm
	TTY  string // e.g. "pts/1"
	User string // resolved username from /proc/<pid>/status Uid line
}
