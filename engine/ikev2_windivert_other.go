//go:build !windows

package main

import (
	"context"
	"errors"
	"net"
)

type winDivertBridge struct{}

func startWinDivertIKE(ctx context.Context, r *ikeResponder) (*winDivertBridge, error) {
	return nil, errors.New("windivert is windows-only")
}

func (wb *winDivertBridge) SendUDP(meta winDivertPeerMeta, srcPort uint16, dst *net.UDPAddr, payload []byte) error {
	return errors.New("windivert is windows-only")
}
