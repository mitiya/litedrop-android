// Package mobile adapts the LiteDrop 0.6.21 protocol for the Android client.
package mobile

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	tokenVersion        = 0x06
	sessionKeyLen       = 32
	tokenNonceLen       = 24
	shortTokenDigits    = "0123456789"
	shortTokenLetters   = "ABCDEFGHJKMNPQRSTVWXYZ"
	shortTokenDigitPct  = 78
	shortTokenGroupSize = 5
	shortTokenGroups    = 4
	shortTokenIDChars   = 8
	shortTokenKeyChars  = 12
	pendingSHAHex       = "0000000000000000000000000000000000000000000000000000000000000000"
)

type fileMeta struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	IsDir  bool   `json:"directory"`
}

type session struct {
	Addr        string
	AltAddrs    []string
	Relay       string
	File        fileMeta
	Ts          int64
	NostrPubKey string
	STDeviceID  string
	STRelays    []string
}

type event struct {
	Phase            string `json:"phase,omitempty"`
	Name             string `json:"name,omitempty"`
	Route            string `json:"route,omitempty"`
	Done             int64  `json:"done,omitempty"`
	Total            int64  `json:"total,omitempty"`
	LongCode         string `json:"longCode,omitempty"`
	ShortCode        string `json:"shortCode,omitempty"`
	QR               string `json:"qr,omitempty"`
	ReverseStatus    string `json:"reverseStatus,omitempty"`
	ShortUnavailable bool   `json:"shortUnavailable,omitempty"`
}

// Observer receives small JSON state messages. File contents stay in Go.
type Observer interface {
	OnEvent(message string)
}

type Operation struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// appError carries a locale-neutral message key across the gomobile binding.
type appError string

func (e appError) Error() string { return "litedrop:" + string(e) }

func NewOperation() *Operation {
	ctx, cancel := context.WithCancel(context.Background())
	return &Operation{ctx: ctx, cancel: cancel}
}

func (op *Operation) Cancel() { op.cancel() }

func emit(observer Observer, state event) {
	if observer != nil {
		data, _ := json.Marshal(state)
		observer.OnEvent(string(data))
	}
}

type identity struct {
	fileMeta
	Token string `json:"token"`
}

// Inspect resolves both token forms and returns metadata with the canonical token.
func (op *Operation) Inspect(input string) (string, error) {
	sess, _, token, err := op.resolve(input)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(identity{fileMeta: sess.File, Token: token})
	return string(data), err
}

func (op *Operation) resolve(input string) (session, []byte, string, error) {
	input = strings.TrimSpace(input)
	if fields := strings.Fields(input); len(fields) == 3 &&
		(strings.EqualFold(fields[0], "litedrop") || strings.EqualFold(fields[0], "litedrop.exe")) && fields[1] == "-recv" {
		input = fields[2]
	}
	if len(input) > 256<<10 {
		return session{}, nil, "", appError("tokenTooLong")
	}
	short := looksLikeShortToken(input)
	sess, key, token, err := parseAnyToken(op.ctx, input, false)
	if err != nil {
		if op.ctx.Err() != nil {
			return session{}, nil, "", op.ctx.Err()
		}
		if short {
			return session{}, nil, "", appError("shortTokenMissing")
		}
		if strings.HasPrefix(err.Error(), "unsupported token version:") {
			return session{}, nil, "", appError("unsupportedTokenVersion")
		}
		return session{}, nil, "", appError("invalidToken")
	}
	if sess.File.Size < 0 || !validName(sess.File.Name) {
		return session{}, nil, "", appError("invalidTokenFile")
	}
	return sess, key, token, nil
}

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && utf8.ValidString(name) &&
		!strings.ContainsAny(name, "/\\:\x00\r\n")
}

func portNumber(text string) (int, error) {
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 {
		return 0, appError("invalidRelayAddress")
	}
	return port, nil
}
