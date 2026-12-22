package domain

import (
	"strings"
	"testing"
)

func TestSSHCommand_TerminatesOptionsBeforeTheDestination(t *testing.T) {
	t.Parallel()
	cmd, err := SSHCommand(SSHOptions{User: "agent", Address: "192.168.122.3"})
	if err != nil {
		t.Fatalf("SSHCommand: %v", err)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "-- agent@192.168.122.3") {
		t.Errorf("ssh argv = %q, want -- before the destination", joined)
	}
}

func TestSSHCommand_RefusesAGuestUserThatLooksLikeAnOption(t *testing.T) {
	t.Parallel()
	if _, err := SSHCommand(SSHOptions{User: "-oProxyCommand=id", Address: "192.168.122.3"}); err == nil {
		t.Fatal("SSHCommand accepted a guest user that ssh would read as an option")
	}
}
