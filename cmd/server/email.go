package main

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Email system: SMTP sender + one-time verification codes / password-reset tokens.
// Zero third-party deps — uses net/smtp + crypto/tls from the standard library.

// -----------------------------------------------------------------------
// email sender
// -----------------------------------------------------------------------

// sendEmail delivers an HTML message via the configured SMTP server. It supports
// implicit TLS (port 465) and STARTTLS (port 587). Returns an error string that
// is safe to surface to the operator.
func sendEmail(cfg SMTPConfig, to, subject, htmlBody string) error {
	if !cfg.Enabled || cfg.Host == "" || cfg.Username == "" {
		return fmt.Errorf("%s", Tz("email.not_configured"))
	}
	// Reject CR/LF in header-bound fields to prevent SMTP header injection.
	if strings.ContainsAny(to, "\r\n") || strings.ContainsAny(subject, "\r\n") || strings.ContainsAny(cfg.FromName, "\r\n") {
		return fmt.Errorf("%s", Tz("email.invalid_header"))
	}
	if cfg.Port == 0 {
		cfg.Port = 465
	}
	fromName := cfg.FromName
	if fromName == "" {
		fromName = "AIOps"
	}
	from := cfg.Username
	headers := fmt.Sprintf("From: %s <%s>\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n",
		mimeEncode(fromName), from, to, mimeEncode(subject))
	msg := []byte(headers + htmlBody)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)

	// Bounded dial + one overall I/O deadline for the whole SMTP conversation.
	// tls.Dial / smtp.SendMail have neither, so a server that accepts TCP but
	// never speaks (classic: port 465 with use_tls=false waiting for a greeting)
	// blocked forever — stalling the single alert-push goroutine (every channel,
	// not just e-mail) and piling up goroutines on the public recovery endpoints.
	dialer := &net.Dialer{Timeout: smtpDialTimeout}
	var conn net.Conn
	var err error
	if cfg.UseTLS {
		// Implicit TLS — dial a TLS connection then run SMTP over it (port 465).
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: cfg.Host})
		if err != nil {
			return fmt.Errorf("%s", Tz("email.tls_failed", err))
		}
	} else {
		conn, err = dialer.Dial("tcp", addr)
		if err != nil {
			return err
		}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(smtpSessionTimeout)) // also covers the STARTTLS-wrapped stream
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		return fmt.Errorf("%s", Tz("email.smtp_handshake_failed", err))
	}
	defer c.Close()
	if !cfg.UseTLS {
		// STARTTLS when offered (what smtp.SendMail did); PlainAuth still refuses
		// to send credentials over an unencrypted non-localhost connection.
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err = c.StartTLS(&tls.Config{ServerName: cfg.Host}); err != nil {
				return err
			}
		}
		if ok, _ := c.Extension("AUTH"); !ok {
			return fmt.Errorf("smtp: server doesn't support AUTH")
		}
	}
	if err = c.Auth(auth); err != nil {
		return fmt.Errorf("%s", Tz("email.smtp_auth_failed", err))
	}
	if err = c.Mail(from); err != nil {
		return fmt.Errorf("%s", Tz("email.sender_error", err))
	}
	if err = c.Rcpt(to); err != nil {
		return fmt.Errorf("%s", Tz("email.recipient_error", err))
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("%s", Tz("email.data_error", err))
	}
	if _, err = w.Write(msg); err != nil {
		return fmt.Errorf("%s", Tz("email.write_error", err))
	}
	if err = w.Close(); err != nil {
		return fmt.Errorf("%s", Tz("email.send_error", err))
	}
	_ = c.Quit()
	return nil
}

// Variables (not constants) only so tests can shorten them.
var (
	smtpDialTimeout    = 10 * time.Second
	smtpSessionTimeout = 60 * time.Second
)

// mimeEncode encodes a header value as an RFC 2047 UTF-8 encoded-word when it
// contains non-ASCII characters. Keeps the header valid for Chinese text.
func mimeEncode(s string) string {
	for _, r := range s {
		if r > 127 {
			return fmt.Sprintf("=?UTF-8?B?%s?=", base64Str(s))
		}
	}
	return s
}

func base64Str(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// -----------------------------------------------------------------------
// verification code & reset-token manager (in-memory, with expiry)
// -----------------------------------------------------------------------

type emailCode struct {
	code          string
	expires       time.Time
	purpose       string // "mfa_unbind" | "reset_password" | "recover_username" | "recover_password"
	email         string
	attempts      int  // wrong-guess counter; the code is voided after too many tries
	mfaAttempts   int  // wrong TOTP tries against this verified code (separate budget)
	emailVerified bool // true = email code was verified but MFA (TOTP) step is still pending
}

type passwordResetToken struct {
	token    string
	username string
	email    string
	expires  time.Time
	used     bool
}

// emailManager tracks one-time verification codes and password-reset tokens.
// All entries are in-memory with TTLs; codes are single-use and consumed on
// first successful verification.
type emailManager struct {
	mu         sync.Mutex
	codes      map[string]emailCode          // key: lowercase email
	resetToken map[string]passwordResetToken // key: token
	lastSent   map[string]time.Time          // key: lowercase email — rate limit
}

func newEmailManager() *emailManager {
	return &emailManager{
		codes:      map[string]emailCode{},
		resetToken: map[string]passwordResetToken{},
		lastSent:   map[string]time.Time{},
	}
}

// genCode generates a 6-digit numeric verification code.
func genCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	}
	return fmt.Sprintf("%06d", n.Int64())
}

// genResetToken generates a 32-char hex reset token.
func genResetToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))
	}
	return hex.EncodeToString(b)
}

// reserveSendLocked claims the 60s send slot for email (check-and-set under one
// lock, so two concurrent requests can't both pass a separate canSend check) and
// opportunistically drops expired codes / tokens / send stamps. Caller holds em.mu.
func (em *emailManager) reserveSendLocked(email string, now time.Time) bool {
	if t, ok := em.lastSent[email]; ok && now.Sub(t) < 60*time.Second {
		return false
	}
	em.lastSent[email] = now
	for k, t := range em.lastSent {
		if now.Sub(t) >= 60*time.Second && k != email {
			delete(em.lastSent, k)
		}
	}
	for k, c := range em.codes {
		if now.After(c.expires) {
			delete(em.codes, k)
		}
	}
	for k, t := range em.resetToken {
		if now.After(t.expires) {
			delete(em.resetToken, k)
		}
	}
	return true
}

// reserveSend claims the per-address send slot for mails that carry no code
// (legacy username-recovery mail). Without it that public endpoint could be used
// to flood a registered mailbox / burn the SMTP quota with no limit at all.
func (em *emailManager) reserveSend(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	em.mu.Lock()
	defer em.mu.Unlock()
	return em.reserveSendLocked(email, time.Now())
}

// issueCode generates and stores a 6-digit code for the given email + purpose.
// TTL is 10 minutes. Returns the code and an error (if rate-limited).
func (em *emailManager) issueCode(email, purpose string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	code := genCode()
	now := time.Now()
	em.mu.Lock()
	defer em.mu.Unlock()
	if !em.reserveSendLocked(email, now) {
		return "", fmt.Errorf("%s", Tz("recovery.rate_limited"))
	}
	em.codes[email] = emailCode{
		code:    code,
		expires: now.Add(10 * time.Minute),
		purpose: purpose,
		email:   email,
	}
	return code, nil
}

// recordSecondFactorFailure counts a wrong TOTP against an email code that has
// already passed markCodeVerified, voiding the code after 5 failures.
//
// markCodeVerified resets the attempt counter for the MFA step, but nothing ever
// incremented it again: a caller holding the mailbox (the exact threat the MFA
// step exists for) could guess the 6-digit TOTP indefinitely for the code's
// 10-minute life. Voiding the code forces a new email (itself 60s-limited).
func (em *emailManager) recordSecondFactorFailure(email, purpose string) {
	email = strings.ToLower(strings.TrimSpace(email))
	em.mu.Lock()
	defer em.mu.Unlock()
	entry, ok := em.codes[email]
	if !ok || entry.purpose != purpose || !entry.emailVerified {
		return
	}
	entry.mfaAttempts++
	if entry.mfaAttempts >= 5 {
		delete(em.codes, email)
		return
	}
	em.codes[email] = entry
}

// verifyCode checks and consumes a one-time code. Returns false if invalid,
// expired, wrong purpose, or already consumed.
func (em *emailManager) verifyCode(email, purpose, code string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	em.mu.Lock()
	defer em.mu.Unlock()
	entry, ok := em.codes[email]
	if !ok || entry.purpose != purpose {
		return false
	}
	if time.Now().After(entry.expires) {
		delete(em.codes, email)
		return false
	}
	// Brute-force guard: a 6-digit code is only 1e6 possibilities, so without a
	// hard attempt cap it could be enumerated within the 10-min TTL (the reset /
	// MFA-unbind endpoints are reachable without a session). Void the code after 5
	// wrong tries — the user must request a new one, which is itself 60s-limited.
	if entry.attempts >= 5 {
		delete(em.codes, email)
		return false
	}
	if !constantTimeEq(entry.code, code) {
		entry.attempts++
		em.codes[email] = entry
		return false
	}
	delete(em.codes, email) // correct: single-use, consume immediately
	return true
}

// markCodeVerified validates the code but does NOT consume it; instead it marks
// the entry as "email-verified" so the front-end can proceed to the MFA (TOTP)
// second-factor step. Returns the matched email address if valid.
func (em *emailManager) markCodeVerified(email, purpose, code string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	em.mu.Lock()
	defer em.mu.Unlock()
	entry, ok := em.codes[email]
	if !ok || entry.purpose != purpose {
		return ""
	}
	if time.Now().After(entry.expires) {
		delete(em.codes, email)
		return ""
	}
	if entry.attempts >= 5 {
		delete(em.codes, email)
		return ""
	}
	if !constantTimeEq(entry.code, code) {
		entry.attempts++
		em.codes[email] = entry
		return ""
	}
	// Do NOT reset any counter here: re-submitting the (known) correct email code
	// used to zero the counter that recordSecondFactorFailure relies on, giving a
	// mailbox holder unlimited TOTP guesses. The TOTP step has its own budget
	// (mfaAttempts) that only a fresh code resets.
	entry.emailVerified = true
	em.codes[email] = entry
	return entry.email
}

// consumeVerifiedCode consumes a code that was previously marked as verified
// via markCodeVerified. Returns the matched email address if valid.
func (em *emailManager) consumeVerifiedCode(email, purpose, code string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	em.mu.Lock()
	defer em.mu.Unlock()
	entry, ok := em.codes[email]
	if !ok || entry.purpose != purpose || !entry.emailVerified {
		return ""
	}
	if time.Now().After(entry.expires) {
		delete(em.codes, email)
		return ""
	}
	// Re-verify the code (the client may have sent a different one)
	if !constantTimeEq(entry.code, code) {
		entry.attempts++
		if entry.attempts >= 3 {
			delete(em.codes, email)
		} else {
			em.codes[email] = entry
		}
		return ""
	}
	delete(em.codes, email)
	return entry.email
}

// issueResetToken creates a one-time password-reset token for username+email.
// TTL is 15 minutes.
func (em *emailManager) issueResetToken(username, email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	tok := genResetToken()
	em.mu.Lock()
	em.resetToken[tok] = passwordResetToken{
		token:    tok,
		username: username,
		email:    email,
		expires:  time.Now().Add(15 * time.Minute),
	}
	em.mu.Unlock()
	return tok
}

// consumeResetToken validates and consumes a reset token. Returns the username
// if valid, "" otherwise.
func (em *emailManager) consumeResetToken(tok string) (username, email string, ok bool) {
	em.mu.Lock()
	defer em.mu.Unlock()
	entry, exists := em.resetToken[tok]
	if !exists || entry.used || time.Now().After(entry.expires) {
		if exists {
			delete(em.resetToken, tok)
		}
		return "", "", false
	}
	entry.used = true
	delete(em.resetToken, tok) // single-use
	return entry.username, entry.email, true
}

// constantTimeEq compares two strings in constant time.
func constantTimeEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var r byte
	for i := 0; i < len(a); i++ {
		r |= a[i] ^ b[i]
	}
	return r == 0
}

// -----------------------------------------------------------------------
// email validation
// -----------------------------------------------------------------------

// validEmail performs a basic RFC-5321-ish format check: contains @, a local
// part, a domain with at least one dot. Good enough to reject garbage without
// pulling in a regex dependency.
func validEmail(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 5 || len(s) > 254 {
		return false
	}
	at := strings.IndexByte(s, '@')
	if at < 1 || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	dot := strings.IndexByte(domain, '.')
	return dot > 0 && dot < len(domain)-1
}
