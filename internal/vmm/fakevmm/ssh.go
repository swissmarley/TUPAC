package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"

	"golang.org/x/crypto/ssh"
)

// serveFakeSSH emulates Remote Login of a macOS base image for `tupac image seal` tests:
// it accepts admin/admin, drains each command's stdin and reports success. It never runs
// anything on the host (the fake VMM runs on the developer's machine or CI).
func serveFakeSSH(l net.Listener) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "admin" && string(pass) == "admin" {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(signer)
	for {
		nc, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
			if err != nil {
				nc.Close()
				return
			}
			go ssh.DiscardRequests(reqs)
			for nch := range chans {
				if nch.ChannelType() != "session" {
					_ = nch.Reject(ssh.UnknownChannelType, "only sessions")
					continue
				}
				ch, creqs, err := nch.Accept()
				if err != nil {
					continue
				}
				go func() {
					defer ch.Close()
					for req := range creqs {
						if req.Type != "exec" {
							_ = req.Reply(false, nil)
							continue
						}
						_ = req.Reply(true, nil)
						_, _ = io.Copy(io.Discard, ch) // the uploaded agent, plist, sudo password
						status := make([]byte, 4)
						binary.BigEndian.PutUint32(status, 0)
						_, _ = ch.SendRequest("exit-status", false, status)
						return
					}
				}()
			}
		}()
	}
}
