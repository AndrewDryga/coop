// sshagentclient is the box side of the SSH channel's live test: a real agent-protocol client (what
// ssh-add -l does) run in a container against the socket on the channel volume.
package main

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Println("USAGE: sshagentclient <socket>")
		os.Exit(2)
	}
	socket := os.Args[1]
	conn, err := net.Dial("unix", socket)
	if err != nil {
		fmt.Println("NOCONNECT", err)
		os.Exit(3)
	}
	defer conn.Close()
	client := agent.NewClient(conn)
	keys, err := client.List()
	if err != nil {
		fmt.Println("LISTFAILED", err)
		os.Exit(4)
	}
	for _, key := range keys {
		fmt.Println("KEY", ssh.FingerprintSHA256(key), key.Comment)
	}
	if client.RemoveAll() == nil {
		fmt.Println("REMOVEALL allowed")
	} else {
		fmt.Println("REMOVEALL refused")
	}
	// The box must not be able to replace the socket with one of its own.
	if os.Remove(socket) == nil {
		fmt.Println("UNLINK allowed")
	} else {
		fmt.Println("UNLINK refused")
	}
}
