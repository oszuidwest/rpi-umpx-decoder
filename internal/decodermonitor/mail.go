package decodermonitor

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	guid       = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	safeCode   = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	aadstsCode = regexp.MustCompile(`AADSTS\d+`)
)

// EmailConfig uses the same client-credentials fields as zwfm-encoder, without
// depending on that application or distributing tenant credentials in source.
type EmailConfig struct {
	TenantID     string `json:"tenant_id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	FromAddress  string `json:"from_address"`
	Recipients   string `json:"recipients"`
}

// Validate checks local configuration only, never fetching a token or mail.
func (c *EmailConfig) Validate() error {
	if c == nil || !guid.MatchString(c.TenantID) || !guid.MatchString(c.ClientID) {
		return fmt.Errorf("M365 tenant_id and client_id must be GUIDs")
	}
	if strings.TrimSpace(c.ClientSecret) == "" {
		return fmt.Errorf("M365 client_secret is required")
	}
	if !bareAddress(c.FromAddress) {
		return fmt.Errorf("M365 from_address must be a bare mailbox address")
	}
	recipients := c.recipients()
	if len(recipients) == 0 || len(recipients) > 100 {
		return fmt.Errorf("M365 requires between 1 and 100 recipients")
	}
	for _, recipient := range recipients {
		if !bareAddress(recipient) {
			return fmt.Errorf("M365 recipients must be comma-separated bare mailbox addresses")
		}
	}
	return nil
}

func bareAddress(value string) bool {
	if strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address == value
}

func (c *EmailConfig) recipients() []string {
	var result []string
	for part := range strings.SplitSeq(c.Recipients, ",") {
		if address := strings.TrimSpace(part); address != "" {
			result = append(result, address)
		}
	}
	return result
}

// NewMailSender uses the same Graph credential/config approach as zwfm-encoder,
// but is self-contained and never fetches tokens until real mail is delivered.
func NewMailSender(cfg *Config) (Sender, error) {
	if !cfg.SendMail {
		return nil, nil
	}
	email, err := LoadEmail(cfg.EmailFile)
	if err != nil {
		return nil, err
	}
	return newGraphSender(&email), nil
}

// noRedirect never forwards credentials, tokens or heartbeat URLs elsewhere.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// newNoRedirectClient returns a client that uses the default transport and
// never follows redirects.
func newNoRedirectClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: noRedirect}
}

// drainClose discards up to 4 KiB of the body, so the connection can be
// reused, and closes it.
func drainClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

type graphSender struct {
	config     EmailConfig
	recipients []graphRecipient
	client     *http.Client
	tokenURL   string
	mailURL    string
}

func newGraphSender(cfg *EmailConfig) *graphSender {
	var recipients []graphRecipient
	for _, address := range cfg.recipients() {
		var recipient graphRecipient
		recipient.EmailAddress.Address = address
		recipients = append(recipients, recipient)
	}
	return &graphSender{
		config:     *cfg,
		recipients: recipients,
		client:     newNoRedirectClient(30 * time.Second),
		tokenURL:   "https://login.microsoftonline.com/" + cfg.TenantID + "/oauth2/v2.0/token",
		mailURL:    "https://graph.microsoft.com/v1.0/users/" + url.PathEscape(cfg.FromAddress) + "/sendMail",
	}
}

type graphRecipient struct {
	EmailAddress struct {
		Address string `json:"address"`
	} `json:"emailAddress"`
}

type graphMessage struct {
	Subject string `json:"subject"`
	Body    struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body"`
	ToRecipients []graphRecipient `json:"toRecipients"`
}

// SendMail performs one attempt. The runner durably retries failures, including
// Retry-After, rather than sleeping inside the observation loop or losing mail.
// Tokens are short-lived, fetched per attempt and never persisted or logged.
func (c *graphSender) SendMail(ctx context.Context, subject, body string) error {
	message := graphMessage{Subject: subject, ToRecipients: c.recipients}
	message.Body.ContentType, message.Body.Content = "Text", body
	data, err := json.Marshal(struct {
		Message graphMessage `json:"message"`
	}{message})
	if err != nil {
		return fmt.Errorf("encode M365 notification: %w", err)
	}
	token, err := c.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.mailURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create M365 mail request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer drainClose(resp)
	if resp.StatusCode != http.StatusAccepted {
		return rejected(resp, false, time.Now())
	}
	return nil
}

func (c *graphSender) token(ctx context.Context) (string, error) {
	form := url.Values{
		"client_id": {c.config.ClientID}, "client_secret": {c.config.ClientSecret},
		"scope": {"https://graph.microsoft.com/.default"}, "grant_type": {"client_credentials"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("create M365 token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", rejected(resp, true, time.Now())
	}
	const limit = 64 << 10
	data, err := readAtMost(resp.Body, limit)
	if len(data) > limit {
		return "", fmt.Errorf("M365 token response oversized")
	}
	if err != nil {
		return "", fmt.Errorf("M365 token response unavailable (%s)", transportKind(err))
	}
	var token struct {
		AccessToken string `json:"access_token"`
		Type        string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &token); err != nil || token.AccessToken == "" ||
		!strings.EqualFold(token.Type, "Bearer") || token.ExpiresIn <= 0 || strings.ContainsAny(token.AccessToken, "\r\n\x00 ") {
		return "", fmt.Errorf("M365 token response is invalid")
	}
	return token.AccessToken, nil
}

func (c *graphSender) do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		// Shutdown passes through; a deadline is a timeout like any other.
		if errors.Is(req.Context().Err(), context.Canceled) {
			return nil, context.Canceled
		}
		// Do not echo upstream/transport errors: OAuth diagnostics can carry secrets.
		return nil, fmt.Errorf("M365 request failed (%s)", transportKind(err))
	}
	return resp, nil
}

// transportKind names the class of a transport error without its text, which
// quotes the URL (the heartbeat URL holds a token).
func transportKind(err error) string {
	var dns *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case strings.Contains(err.Error(), "tls: "): // every crypto/tls error, alerts included
		return "tls"
	}
	return "other"
}

type deliveryError struct {
	status     int
	code       string // Graph error.code or AADSTS code, never the raw body
	token      bool   // the token request was rejected, not sendMail
	retryAfter time.Time
}

func (e *deliveryError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("M365 request rejected (HTTP %d, %s)", e.status, e.code)
	}
	return fmt.Sprintf("M365 request rejected (HTTP %d)", e.status)
}

// messageRejected reports whether Graph refused this message itself: a
// sendMail 400. Only such mail is dead-lettered. Sender, recipients and
// credentials are the same for every mail, so a token rejection or any other
// sendMail status (401, 403, a 404 for a missing sender mailbox) would hit
// every message and keeps retrying at the head of the queue.
func (e *deliveryError) messageRejected() bool {
	return !e.token && e.status == http.StatusBadRequest
}

// rejected keeps a Retry-After deadline, bounded to 24 hours, and the error
// code from the body.
func rejected(resp *http.Response, token bool, now time.Time) error {
	result := &deliveryError{status: resp.StatusCode, token: token}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var graph struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &graph) // a token error holds a string here
	code := cmp.Or(graph.Error.Code, string(aadstsCode.Find(data)))
	if safeCode.MatchString(code) {
		result.code = code
	}
	value := resp.Header.Get("Retry-After")
	var delay time.Duration
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil && secs > 0 {
		delay = time.Duration(min(secs, 86400)) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		delay = at.Sub(now)
	}
	if delay > 0 {
		result.retryAfter = now.Add(min(delay, 24*time.Hour))
	}
	return result
}
