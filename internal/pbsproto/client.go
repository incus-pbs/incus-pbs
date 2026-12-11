package pbsproto

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http2"
)

// ProtocolBackup is the upgrade token of the backup protocol.
const ProtocolBackup = "proxmox-backup-protocol-v1"

// Repository is [[user@realm[!token]@]host[:port]:]datastore.
type Repository struct {
	AuthID string // user@realm or user@realm!token
	Host   string // without brackets
	Port   int
	Store  string
}

// ParseRepository parses the proxmox-backup-client repository syntax.
func ParseRepository(s string) (Repository, error) {
	r := Repository{AuthID: "root@pam", Host: "localhost", Port: 8007}
	i := strings.LastIndex(s, ":")
	if i < 0 {
		r.Store = s
		return r, nil
	}
	r.Store, s = s[i+1:], s[:i]
	if j := strings.LastIndex(s, "@"); j >= 0 {
		r.AuthID, s = s[:j], s[j+1:]
	}
	host := s
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 {
			return r, fmt.Errorf("repository %q: bad IPv6 address", s)
		}
		host, s = s[1:end], s[end+1:]
		if strings.HasPrefix(s, ":") {
			p, err := strconv.Atoi(s[1:])
			if err != nil {
				return r, fmt.Errorf("repository port: %w", err)
			}
			r.Port = p
		}
	} else if k := strings.LastIndex(s, ":"); k >= 0 {
		p, err := strconv.Atoi(s[k+1:])
		if err != nil {
			return r, fmt.Errorf("repository port: %w", err)
		}
		host, r.Port = s[:k], p
	}
	r.Host = host
	if r.Store == "" || r.Host == "" {
		return r, fmt.Errorf("repository %q incomplete", s)
	}
	return r, nil
}

// ConnectOptions describe a backup session.
type ConnectOptions struct {
	Repository  string
	Namespace   string
	Secret      string // API token secret or password
	Fingerprint string // sha256 cert fingerprint "aa:bb:..."; "" = system CAs
	BackupType  string // vm | ct | host
	BackupID    string
	BackupTime  int64
	DialTimeout time.Duration
}

// Conn is an upgraded backup-protocol connection (HTTP/2).
type Conn struct {
	raw  net.Conn
	h2   *http2.ClientConn
	base string
}

func tlsConfig(host, fingerprint string) (*tls.Config, error) {
	cfg := &tls.Config{ServerName: host, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12}
	if fingerprint == "" {
		return cfg, nil
	}
	want, err := hex.DecodeString(strings.ReplaceAll(fingerprint, ":", ""))
	if err != nil || len(want) != 32 {
		return nil, fmt.Errorf("bad fingerprint %q", fingerprint)
	}
	// Pin the leaf certificate like proxmox-backup-client --fingerprint.
	cfg.InsecureSkipVerify = true
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("no server certificate")
		}
		got := sha256.Sum256(cs.PeerCertificates[0].Raw)
		if !bytes.Equal(got[:], want) {
			return fmt.Errorf("server certificate fingerprint %x does not match", got)
		}
		return nil
	}
	return cfg, nil
}

func dialTLS(ctx context.Context, r Repository, fingerprint string, timeout time.Duration) (*tls.Conn, error) {
	cfg, err := tlsConfig(r.Host, fingerprint)
	if err != nil {
		return nil, err
	}
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}, Config: cfg}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(r.Host, strconv.Itoa(r.Port)))
	if err != nil {
		return nil, err
	}
	return c.(*tls.Conn), nil
}

// authHeader returns the Authorization/Cookie headers for the repository.
// API tokens are sent directly; passwords are exchanged for a ticket.
func authHeaders(ctx context.Context, r Repository, o ConnectOptions) (http.Header, error) {
	h := http.Header{}
	if strings.Contains(r.AuthID, "!") {
		h.Set("Authorization", "PBSAPIToken="+r.AuthID+":"+o.Secret)
		return h, nil
	}
	cfg, err := tlsConfig(r.Host, o.Fingerprint)
	if err != nil {
		return nil, err
	}
	cfg.NextProtos = nil
	cl := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	form := url.Values{"username": {r.AuthID}, "password": {o.Secret}}
	u := fmt.Sprintf("https://%s/api2/json/access/ticket", net.JoinHostPort(r.Host, strconv.Itoa(r.Port)))
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Data struct {
			Ticket string `json:"ticket"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("login: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Data.Ticket == "" {
		return nil, fmt.Errorf("login: no ticket (%v)", err)
	}
	h.Set("Cookie", "PBSAuthCookie="+url.QueryEscape(out.Data.Ticket))
	return h, nil
}

// bufConn replays bytes the HTTP/1.1 reader buffered past the 101 response.
type bufConn struct {
	net.Conn
	r io.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// ConnectBackup starts a backup session: GET /api2/json/backup with
// "Upgrade: proxmox-backup-protocol-v1", then HTTP/2 on the same connection.
func ConnectBackup(ctx context.Context, o ConnectOptions) (*Conn, error) {
	r, err := ParseRepository(o.Repository)
	if err != nil {
		return nil, err
	}
	hdr, err := authHeaders(ctx, r, o)
	if err != nil {
		return nil, err
	}
	tc, err := dialTLS(ctx, r, o.Fingerprint, o.DialTimeout)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"store":       {r.Store},
		"backup-type": {o.BackupType},
		"backup-id":   {o.BackupID},
		"backup-time": {strconv.FormatInt(o.BackupTime, 10)},
	}
	if o.Namespace != "" {
		q.Set("ns", o.Namespace)
	}
	var req bytes.Buffer
	fmt.Fprintf(&req, "GET /api2/json/backup?%s HTTP/1.1\r\n", q.Encode())
	fmt.Fprintf(&req, "Host: %s\r\n", net.JoinHostPort(r.Host, strconv.Itoa(r.Port)))
	fmt.Fprintf(&req, "Connection: upgrade\r\nUpgrade: %s\r\n", ProtocolBackup)
	for k, vs := range hdr {
		for _, v := range vs {
			fmt.Fprintf(&req, "%s: %s\r\n", k, v)
		}
	}
	req.WriteString("\r\n")
	if dl, ok := ctx.Deadline(); ok {
		_ = tc.SetDeadline(dl)
	} else {
		_ = tc.SetDeadline(time.Now().Add(60 * time.Second))
	}
	if _, err := tc.Write(req.Bytes()); err != nil {
		tc.Close()
		return nil, err
	}
	br := bufio.NewReader(tc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		tc.Close()
		return nil, fmt.Errorf("backup upgrade: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		tc.Close()
		return nil, fmt.Errorf("backup upgrade: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	_ = tc.SetDeadline(time.Time{})
	conn := &bufConn{Conn: tc, r: br}
	tr := &http2.Transport{ReadIdleTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}
	cc, err := tr.NewClientConn(conn)
	if err != nil {
		tc.Close()
		return nil, fmt.Errorf("http2: %w", err)
	}
	return &Conn{raw: tc, h2: cc, base: "https://" + r.Host}, nil
}

// APIError is a non-2xx answer of the server.
type APIError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// do sends a request and returns the raw response body (2xx only).
func (c *Conn) do(ctx context.Context, method, path string, q url.Values, ctype string, body []byte) ([]byte, error) {
	u := c.base + "/" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	resp, err := c.h2.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return b, nil
}

// call sends a request and decodes {"data": ...} into out (may be nil).
func (c *Conn) call(ctx context.Context, method, path string, q url.Values, jsonBody any, out any) error {
	var body []byte
	ctype := ""
	if jsonBody != nil {
		var err error
		if body, err = json.Marshal(jsonBody); err != nil {
			return err
		}
		ctype = "application/json"
	}
	b, err := c.do(ctx, method, path, q, ctype, body)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("%s %s: decoding response: %w", method, path, err)
	}
	return json.Unmarshal(env.Data, out)
}

// Close drops the connection. Before Finish this aborts the backup and the
// server removes the unfinished snapshot.
func (c *Conn) Close() error {
	if c.h2 != nil {
		_ = c.h2.Close()
	}
	return c.raw.Close()
}
