package main

import (
	"bufio"
	"io"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"
)

// fakeMailServer speaks just enough SMTP, without encryption.
type fakeMailServer struct {
	listener   net.Listener
	mu         sync.Mutex
	messages   []string
	reject     bool
	rejectOnly string // part of an address
	refused    int
}

func newFakeMailServer(t *testing.T) *fakeMailServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeMailServer{listener: l}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *fakeMailServer) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	say := func(line string) { io.WriteString(conn, line+"\r\n") }
	say("220 ready")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch verb := strings.ToUpper(strings.Fields(line + " x")[0]); verb {
		case "RCPT":
			s.mu.Lock()
			reject := s.reject || s.rejectOnly != "" && strings.Contains(line, s.rejectOnly)
			if reject {
				s.refused++
			}
			s.mu.Unlock()
			if reject {
				say("554 not verified")
				continue
			}
			say("250 ok")
		case "DATA":
			say("354 go")
			var message strings.Builder
			for {
				part, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if part == ".\r\n" {
					break
				}
				message.WriteString(part)
			}
			s.mu.Lock()
			s.messages = append(s.messages, message.String())
			s.mu.Unlock()
			say("250 ok")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (s *fakeMailServer) config() mailConfig {
	address := s.listener.Addr().(*net.TCPAddr)
	return mailConfig{Host: "127.0.0.1", Port: address.Port, From: "Cairn <no-reply@cairn.test>"}
}

func (s *fakeMailServer) received(t *testing.T) []string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, raw := range s.messages {
		message, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(quotedprintable.NewReader(message.Body))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, message.Header.Get("To")+"\n"+string(body))
	}
	return out
}

func TestInvitationIsMailed(t *testing.T) {
	server := newFakeMailServer(t)
	i := newSignupInstance(t, "invite")
	i.a.options.PublicURL = "https://logs.example.test"
	i.s.catalog.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES('tenant_default','boss','owner',0)")
	boss, landed := i.signIn("boss", "boss@example.test")
	if boss == nil {
		t.Fatal(landed)
	}
	invite := func(email string) map[string]any {
		return boss.request("POST", "invitations", map[string]string{"email": email, "role": "viewer"})
	}
	if got := invite("quiet@example.test")["email"]; got != "" {
		t.Fatal("mail is off:", got)
	}

	i.a.options.Mail = server.config()
	reply := invite("new@example.test")
	sent := server.received(t)
	if reply["email"] != "sent" || len(sent) != 1 {
		t.Fatal(reply["email"], len(sent))
	}
	for _, want := range []string{"<new@example.test>", "boss@example.test", "组织「Default」", "https://logs.example.test" + reply["path"].(string)} {
		if !strings.Contains(sent[0], want) {
			t.Error("the message lacks", want, "\n", sent[0])
		}
	}

	// A name that a mail program would link does not travel.
	i.s.catalog.Exec("UPDATE tenants SET name='Claim prize at evil.example' WHERE id='tenant_default'")
	invite("other@example.test")
	if sent = server.received(t); len(sent) != 2 || strings.Contains(sent[1], "evil.example") {
		t.Fatal("the organisation name was mailed", sent)
	}

	// A refused message leaves a usable invitation.
	server.mu.Lock()
	server.reject = true
	server.mu.Unlock()
	reply = invite("third@example.test")
	if reply["email"] != "failed" || reply["token"] == "" {
		t.Fatal(reply)
	}

	for n := 0; n < inviteMailsPerDay; n++ {
		i.s.catalog.Exec("INSERT INTO invitations(id,tenant_id,email,role,token_hash,invited_by,created_at,expires_at,revoked_at) SELECT ?,'tenant_default','x@example.test','viewer',?,invited_by,created_at,expires_at,1 FROM invitations LIMIT 1", newID("inv"), newID("hash"))
	}
	if got := invite("fourth@example.test")["email"]; got != "limited" {
		t.Fatal("no daily limit:", got)
	}
}

func TestMailRequiresEncryption(t *testing.T) {
	server := newFakeMailServer(t)
	m := server.config()
	m.Host = "smtp.example.test"
	m.dial = func(string) (net.Conn, error) { return net.Dial("tcp", server.listener.Addr().String()) }
	if err := m.send("a@example.test", "s", "t"); err == nil || len(server.received(t)) != 0 {
		t.Fatal("sent in the clear", err)
	}
	for name, c := range map[string]struct {
		mail mailConfig
		url  string
	}{
		"no public URL":         {mailConfig{Host: "h", From: "a@b.test"}, ""},
		"no sender":             {mailConfig{Host: "h"}, "https://x.test"},
		"password without user": {mailConfig{Host: "h", From: "a@b.test", Password: "p"}, "https://x.test"},
		"settings without host": {mailConfig{From: "a@b.test"}, "https://x.test"},
	} {
		if checkMail(c.mail, c.url) == nil {
			t.Error("accepted", name)
		}
	}
}

func TestNamesLikeAddressesAreFound(t *testing.T) {
	for name, want := range map[string]bool{
		"evil.example": true, "请访问 evil.com，领取奖金": true, "请访问evil.com领取": true, "go to evil.com, now": true, "(evil.com)": true, "evil.com。": true,
		"evil.xn--p1ai": true, "evil.中国": true, "https:evil": true, "WWW.x": true, "1.2.3.4": true,
		"Acme Inc.": false, "支付平台 v2.0": false, "生产环境。日志": false, "A.B. 公司": false, "Team 1.5": false, "三国: 魏": false,
	} {
		if linkLike.MatchString(name) != want {
			t.Error(name, "want", want)
		}
	}
}
