// Package gitssh is a small SSH git server for tests: it serves the bare
// repositories of a folder, read-only, to the keys a test allows.
package gitssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Server is a running test server.
type Server struct {
	// URL is ssh://git@127.0.0.1:port; add "/name.git".
	URL string
	// KnownHosts is the server's known_hosts line.
	KnownHosts string

	root  string
	mutex sync.Mutex
	keys  [][]byte
}

// Start serves the bare repositories under root until the test ends.
func Start(t *testing.T, root string) *Server {
	t.Helper()
	var private ed25519.PrivateKey
	var err error
	_, private, err = ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var signer ssh.Signer
	signer, err = ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	var listener net.Listener
	listener, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var server *Server = &Server{
		URL:        "ssh://git@" + listener.Addr().String(),
		KnownHosts: knownhosts.Line([]string{listener.Addr().String()}, signer.PublicKey()) + "\n",
		root:       root,
	}
	var config *ssh.ServerConfig = &ssh.ServerConfig{PublicKeyCallback: server.checkKey}
	config.AddHostKey(signer)
	go func() {
		for {
			var connection net.Conn
			var acceptErr error
			connection, acceptErr = listener.Accept()
			if acceptErr != nil {
				return
			}
			go server.serve(connection, config)
		}
	}()
	return server
}

// Allow accepts a public key (an authorized_keys line) from now on, and
// only that one.
func (s *Server) Allow(t *testing.T, publicKey string) {
	t.Helper()
	var key ssh.PublicKey
	var err error
	key, _, _, _, err = ssh.ParseAuthorizedKey([]byte(publicKey))
	if err != nil {
		t.Fatal(err)
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.keys = [][]byte{key.Marshal()}
}

func (s *Server) checkKey(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for _, allowed := range s.keys {
		if bytes.Equal(allowed, key.Marshal()) {
			return &ssh.Permissions{}, nil
		}
	}
	return nil, errors.New("unknown key")
}

// uploadPack is the only command served: git fetch and ls-remote.
var uploadPack *regexp.Regexp = regexp.MustCompile(`^git-upload-pack '/([a-z0-9-]+\.git)'$`)

func (s *Server) serve(connection net.Conn, config *ssh.ServerConfig) {
	defer func() { _ = connection.Close() }()
	var channels <-chan ssh.NewChannel
	var requests <-chan *ssh.Request
	var err error
	_, channels, requests, err = ssh.NewServerConn(connection, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for offered := range channels {
		if offered.ChannelType() != "session" {
			_ = offered.Reject(ssh.UnknownChannelType, "sessions only")
			continue
		}
		var channel ssh.Channel
		var channelRequests <-chan *ssh.Request
		channel, channelRequests, err = offered.Accept()
		if err != nil {
			return
		}
		go s.session(channel, channelRequests)
	}
}

func (s *Server) session(channel ssh.Channel, requests <-chan *ssh.Request) {
	defer func() { _ = channel.Close() }()
	for request := range requests {
		if request.Type != "exec" {
			_ = request.Reply(request.Type == "env", nil)
			continue
		}
		var command struct{ Line string }
		_ = ssh.Unmarshal(request.Payload, &command)
		_ = request.Reply(true, nil)
		var status uint32 = 0
		var match []string = uploadPack.FindStringSubmatch(command.Line)
		if match == nil {
			_, _ = fmt.Fprintln(channel.Stderr(), "ERROR: Repository not found.")
			status = 1
		} else {
			var cmd *exec.Cmd = exec.CommandContext(context.Background(), "git", "upload-pack", filepath.Join(s.root, match[1])) // #nosec G204 -- test server, name checked above
			cmd.Stdout = channel
			cmd.Stderr = channel.Stderr()
			var input io.WriteCloser
			input, _ = cmd.StdinPipe()
			var err error = cmd.Start()
			if err == nil {
				go func() {
					_, _ = io.Copy(input, channel)
					_ = input.Close()
				}()
				err = cmd.Wait()
			}
			if err != nil {
				status = 1
			}
		}
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		return
	}
}
