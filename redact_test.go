package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMaskingHidesCredentials(t *testing.T) {
	r, err := newRedactor(nil)
	if err != nil {
		t.Fatal(err)
	}
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.dBjftJeZ4CVP"
	// Every text holds hunter2 or the secret given, and must keep "after".
	for text, secret := range map[string]string{
		`Authorization: Basic dXNlcjpodW50ZXIy after`:                                   "dXNlcjpodW50ZXIy",
		`curl -H "Authorization: Basic dXNlcjpodW50ZXIy" after`:                         "dXNlcjpodW50ZXIy",
		`login with Basic dXNlcjpodW50ZXIy after`:                                       "dXNlcjpodW50ZXIy",
		`Authorization: token hunter2 after`:                                            "",
		"Authorization: Digest username=\"a\", response=\"hunter2\"\nafter":             "",
		`map[Authorization:[Basic dXNlcjpodW50ZXIy] X:[after]]`:                         "dXNlcjpodW50ZXIy",
		`Cookie: a=1; session=hunter2; b="hunter2" after`:                               "",
		`Set-Cookie: sid=hunter2; Path=/ after`:                                         "",
		`{'cookie': 'a=1; s=hunter2', 'x': 'after'}`:                                    "",
		`postgres://app:hunter2@db:5432/after`:                                          "",
		`redis://:hunter2@cache:6379/after`:                                             "",
		`amqp://app:p@hunter2@mq.example.com/after`:                                     "",
		`app:hunter2@tcp(db:3306)/after`:                                                "",
		`body={\"user\":\"bob\",\"password\":\"hunter2\"} after`:                        "",
		`body={\"password\":\"x\\\"hunter2\",\"n\":1} after`:                            "",
		`{\\\"password\\\":\\\"hunter2\\\"} after`:                                      "",
		`got {"password":"x\"hunter2"} after`:                                           "",
		`"password"=>"hunter2" after`:                                                   "",
		`DB_PASSWORD=hunter2 after`:                                                     "",
		`dbPassword: hunter2 after`:                                                     "",
		`password_old=hunter2 after`:                                                    "",
		`pwd=hunter2 after`:                                                             "",
		`SMTP_PASS=hunter2 after`:                                                       "",
		`passphrase="correct hunter2" after`:                                            "",
		`aws_secret_access_key=hunter2 after`:                                           "",
		`AccountKey=hunter2 after`:                                                      "",
		`密码：hunter2 after`:                                                              "",
		`<wsse:Password Type="x">hunter2</wsse:Password> after`:                         "",
		`deploy --db-password hunter2 after`:                                            "",
		`https://x.blob/y?se=1&sig=hunter2 after`:                                       "",
		`tokens=hunter2 after`:                                                          "",
		`jwt ` + jwt + ` after`:                                                         "dBjftJeZ4CVP",
		`ghp_abcdefghijklmnopqrstuvwxyz0123456789 after`:                                "abcdefghij",
		`AKIAIOSFODNN7EXAMPLE after`:                                                    "IOSFODNN",
		`https://hooks.slack.com/services/T0/B0/hunter2 after`:                          "",
		"-----BEGIN RSA PRIVATE KEY-----\nhunter2\n-----END RSA PRIVATE KEY----- after": "",
		`card 4111 1111 1111 1111 after`:                                                "1111 1111",
		`card 4111111111111111 after`:                                                   "41111111",
		`身份证11010519491231002X after`:                                                   "11010519491231002X",
	} {
		if secret == "" {
			secret = "hunter2"
		}
		got := r.text(text)
		if strings.Contains(got, secret) || !strings.Contains(got, "after") {
			t.Errorf("%s\n -> %s", text, got)
		}
		if again := r.text(got); again != got {
			t.Errorf("masking twice changes the text: %s -> %s", got, again)
		}
	}
	// Cut off by a preview.
	for _, text := range []string{`{"passphrase":"correct hunter2`, "-----BEGIN PRIVATE KEY-----\nhunter2"} {
		if got := r.text(text); strings.Contains(got, "hunter2") {
			t.Error(got)
		}
	}
}

func TestMaskingKeepsWhatIsNeededToTroubleshoot(t *testing.T) {
	r, _ := newRedactor(nil)
	for _, text := range []string{
		"max_tokens=4096 prompt_tokens: 512, total_tokens: 9",
		"basic configuration loaded",
		"PWD=/srv/app OLDPWD=/srv",
		"GET https://api.example.com:8443/v1/orders?page=2 200",
		"order 4111111111111112 id 110105194912310021 ts 1798292785003123456",
		"trace 4bf92f3577b34da6a3ce929d0e0e4736 span 00f067aa0ba902b7",
		"microphone: on, automobile: 3",
		"passed: 12, tokenizer=fast, token_type=jwt, token_id=7",
		"connect db:5432 refused, retry --token-file /run/x",
		"SELECT secret_name FROM t WHERE id = 3",
	} {
		if got := r.text(text); got != text {
			t.Errorf("%s\n -> %s", text, got)
		}
	}
	var fields map[string]any
	dec := json.NewDecoder(strings.NewReader(`{"tokens":{"input":12},"max_tokens":4096,"pass":true,"PWD":"/srv","token_type":"jwt",
		"pwd":"s1","cookies":{"a":"s2"},"tokens_old":["s3"],"db_password_old":"s4","credentials":{"user":"s5"},"X-Auth":"s6","auth":{"pass":"s7"},
		"headers":[{"name":"Authorization","value":"s8"},["x-api-key","s9"]],"raw":["Cookie","s10","Accept","ok"],"dsn":"mysql://a:s11@db/x","token":123456}`))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		t.Fatal(err)
	}
	got := asText(r.clean(fields))
	for _, kept := range []string{`{"input":12}`, `"max_tokens":4096`, `"pass":true`, `"/srv"`, `"token_type":"jwt"`, `"Accept","ok"`, "@db/x"} {
		if !strings.Contains(got, kept) {
			t.Error("lost", kept, got)
		}
	}
	for _, secret := range []string{`"s1"`, `"s2"`, `"s3"`, `"s4"`, `"s5"`, `"s6"`, `"s7"`, `"s8"`, `"s9"`, `"s10"`, "s11", "123456"} {
		if strings.Contains(got, secret) {
			t.Error("shows", secret, got)
		}
	}
}

// An AI key must not see a secret in any of the ways it can ask for a log.
func TestAIQueriesDoNotShowCredentials(t *testing.T) {
	s := testStore(t, t.TempDir())
	_, c := adminApp(t, s)
	write := c.request("POST", "keys", keySpec{Name: "w", Type: "write"})["secret"].(string)
	read := c.request("POST", "keys", keySpec{Name: "r", Type: "ai_read"})["secret"].(string)
	now := time.Now().UTC()
	line, _ := json.Marshal(map[string]any{"service": "api", "timestamp": now.Format(time.RFC3339Nano),
		"message": "connect postgres://app:hunter2@db/shop", "attributes": map[string]any{"pwd": "hunter2", "db": map[string]string{"dsn": "mysql://root:hunter2@db/x"}}})
	post(t, c.h, "/ingest/ndjson", write, "application/x-ndjson", "", "", line, 200)
	for _, statement := range []string{"SELECT message,attributes FROM logs", "SELECT msg_preview FROM logs", "SELECT json_extract_string(attributes,'/pwd') AS x FROM logs", "SELECT attributes.db FROM logs"} {
		raw, _ := json.Marshal(queryInput{SQL: statement, Range: window{now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)}})
		if got := string(post(t, c.h, "/v1/query", read, "application/json", "", "", raw, 200)); strings.Contains(got, "hunter2") || !strings.Contains(got, "[redacted]") {
			t.Error(statement, got)
		}
	}
}

func BenchmarkMasking(b *testing.B) {
	r, _ := newRedactor(nil)
	line := `2026-01-02 INFO GET https://api.example.com/v1/orders?page=2 user=42 status=200 took=13ms {"trace":"4bf92f3577b34da6","path":"/v1/orders"}`
	b.SetBytes(int64(len(line)))
	for range b.N {
		r.text(line)
	}
}
