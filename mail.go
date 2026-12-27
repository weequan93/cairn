package main

import (
	"bytes"
	"crypto/tls"
	"database/sql"
	"errors"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Mail goes out over SMTP, which Amazon SES, SendGrid and most other services
// accept, so choosing one is configuration only.
type mailConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	From     string `json:"from"`
	Password string `json:"-"`
	// dial replaces the network connection in tests.
	dial func(address string) (net.Conn, error)
}

// Anyone who can sign up can invite, so one person's mail is limited across all
// their organisations.
const inviteMailsPerDay = 50

const mailTimeout = 10 * time.Second

func (m mailConfig) enabled() bool { return m.Host != "" }

func checkMail(m mailConfig, publicURL string) error {
	if !m.enabled() {
		if m.From != "" || m.Username != "" || m.Password != "" {
			return errors.New("set mail.host to send mail")
		}
		return nil
	}
	if publicURL == "" {
		return errors.New("mail needs public_url for the links it sends")
	}
	if _, err := netmail.ParseAddress(m.From); err != nil {
		return errors.New("mail.from must be an email address")
	}
	if m.Port < 0 || m.Port > 65535 {
		return errors.New("invalid mail.port")
	}
	if (m.Username == "") != (m.Password == "") {
		return errors.New("mail.username and CAIRN_MAIL_PASSWORD go together")
	}
	return nil
}

func localHost(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// send hands one plain text message to the mail server. The connection must be
// encrypted unless the server is on this machine.
func (m mailConfig) send(to, subject, text string) error {
	from, err := netmail.ParseAddress(m.From)
	if err != nil {
		return err
	}
	port := m.Port
	if port == 0 {
		port = 587
	}
	dial := m.dial
	if dial == nil {
		dial = func(address string) (net.Conn, error) { return net.DialTimeout("tcp", address, mailTimeout) }
	}
	conn, err := dial(net.JoinHostPort(m.Host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(mailTimeout)); err != nil {
		return err
	}
	security := &tls.Config{ServerName: m.Host, MinVersion: tls.VersionTLS12}
	if port == 465 {
		conn = tls.Client(conn, security)
	}
	client, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		return err
	}
	defer client.Close()
	if port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(security); err != nil {
				return err
			}
		} else if !localHost(m.Host) {
			return errors.New("the mail server offers no encryption")
		}
	}
	if m.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", m.Username, m.Password, m.Host)); err != nil {
			return err
		}
	}
	if err := client.Mail(from.Address); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	var message bytes.Buffer
	for _, header := range [][2]string{
		{"From", from.String()}, {"To", (&netmail.Address{Address: to}).String()},
		{"Subject", mime.BEncoding.Encode("UTF-8", subject)}, {"Date", time.Now().UTC().Format(time.RFC1123Z)},
		{"Message-ID", "<" + newID("mail") + "@" + from.Address[strings.LastIndexByte(from.Address, '@')+1:] + ">"},
		{"MIME-Version", "1.0"}, {"Content-Type", "text/plain; charset=UTF-8"}, {"Content-Transfer-Encoding", "quoted-printable"},
		{"Auto-Submitted", "auto-generated"},
	} {
		message.WriteString(header[0] + ": " + header[1] + "\r\n")
	}
	message.WriteString("\r\n")
	body := quotedprintable.NewWriter(&message)
	body.Write([]byte(text))
	if err := body.Close(); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(message.Bytes()); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	// The server has the message once Data closes.
	_ = client.Quit()
	return nil
}

// linkLike matches names a mail program would turn into a link. The person
// inviting chooses the organisation's name, so such a name stays out of mail.
// What follows an address does not matter: in Chinese that is often the next
// word. Losing a harmless name like "node.js" costs little.
var linkLike = regexp.MustCompile(`(?i)://|https?:|www\.|[\p{L}\p{N}-]\.\p{L}{2,}|\d\.\d{1,3}\.\d{1,3}\.\d`)

// mailInvitation reports what happened to the message: "" when mail is not
// configured, else "sent", "limited" or "failed". The invitation stands either
// way and its link can still be passed on by hand.
func (a *application) mailInvitation(tenant, actor, to, path string) string {
	if !a.options.Mail.enabled() {
		return ""
	}
	var recent int
	var organisation string
	var inviter sql.NullString
	err := a.catalog.QueryRow(`SELECT (SELECT count(*) FROM invitations WHERE invited_by=?1 AND created_at>?2),
 (SELECT name FROM tenants WHERE id=?3), (SELECT email FROM users WHERE subject=?1)`, actor, time.Now().Add(-24*time.Hour).UnixMilli(), tenant).Scan(&recent, &organisation, &inviter)
	if err != nil {
		slog.Error("invitation mail not sent", "tenant", tenant, "error", err)
		return "failed"
	}
	if recent > inviteMailsPerDay {
		return "limited"
	}
	named := "一个组织"
	if !linkLike.MatchString(organisation) {
		named = "组织「" + organisation + "」"
	}
	who := "有人"
	if inviter.String != "" {
		who = inviter.String + " "
	}
	text := who + "邀请你加入 Cairn 日志平台上的" + named + "。\r\n\r\n" +
		"打开下面的链接，并用收到这封邮件的邮箱登录：\r\n" + a.options.PublicURL + path + "\r\n\r\n" +
		"链接 7 天内有效。如果你不认识对方，忽略这封邮件即可。\r\n"
	if err := a.options.Mail.send(to, "邀请你加入 Cairn", text); err != nil {
		slog.Warn("invitation mail not sent", "tenant", tenant, "error", err)
		return "failed"
	}
	return "sent"
}
