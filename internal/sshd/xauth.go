package sshd

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
)

// Xauthority address families (X11 Xauth.h).
const (
	xFamilyLocal = 256
	xFamilyWild  = 0xffff
)

// xauthEntry is one record of an Xauthority file.
type xauthEntry struct {
	Family  uint16
	Address string
	Number  string
	Name    string
	Data    []byte
}

// encodeXauth renders entries in the Xauthority binary format: a
// big-endian uint16 family followed by four uint16-length-prefixed
// fields (address, display number, auth name, auth data).
func encodeXauth(entries []xauthEntry) ([]byte, error) {
	var out []byte
	for _, e := range entries {
		out = binary.BigEndian.AppendUint16(out, e.Family)
		for _, f := range [][]byte{[]byte(e.Address), []byte(e.Number), []byte(e.Name), e.Data} {
			if len(f) > 0xffff {
				return nil, errors.New("xauth field too long")
			}
			out = binary.BigEndian.AppendUint16(out, uint16(len(f)))
			out = append(out, f...)
		}
	}
	return out, nil
}

// x11AuthEntries returns the entries for display number n: FamilyLocal
// with the hostname (what Xlib/xcb look up for a loopback display) and
// FamilyWild as a catch-all. cookieHex is the hex cookie from x11-req.
func x11AuthEntries(hostname, number, proto, cookieHex string) ([]xauthEntry, error) {
	data, err := hex.DecodeString(cookieHex)
	if err != nil {
		return nil, err
	}
	return []xauthEntry{
		{Family: xFamilyLocal, Address: hostname, Number: number, Name: proto, Data: data},
		{Family: xFamilyWild, Number: number, Name: proto, Data: data},
	}, nil
}
