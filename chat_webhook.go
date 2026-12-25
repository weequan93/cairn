package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Group chats take only messages in their own form. Which one a webhook belongs
// to follows from its host; every other address gets Cairn's signed JSON.
var chatHosts = map[string]string{
	"hooks.slack.com":     "slack",
	"open.feishu.cn":      "feishu",
	"open.larksuite.com":  "feishu",
	"oapi.dingtalk.com":   "dingtalk",
	"qyapi.weixin.qq.com": "wecom",
}

// chatToken is the query parameter that carries the address of the chat.
var chatToken = map[string]string{"dingtalk": "access_token", "wecom": "key"}

func chatService(u *url.URL) string {
	if u.Scheme != "https" {
		return ""
	}
	return chatHosts[strings.ToLower(u.Host)]
}

// checkChatWebhook accepts the address as the chat service hands it out.
func checkChatWebhook(service string, u *url.URL) error {
	token := chatToken[service]
	if token == "" {
		if u.RawQuery != "" || len(u.Path) < 2 {
			return invalid("Copy the whole webhook address from the chat")
		}
		return nil
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) != 1 || query.Get(token) == "" {
		return invalid("Copy the whole webhook address from the chat")
	}
	return nil
}

// webhookRequest builds one attempt: a text for a chat, else the event itself.
func webhookRequest(ctx context.Context, endpoint, secret string, event []byte, text string, now time.Time) (*http.Request, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("invalid webhook address")
	}
	var message map[string]any
	switch chatService(u) {
	case "slack":
		message = map[string]any{"text": strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)}
	case "feishu":
		// Text here may hold tags such as <at user_id="all">.
		message = map[string]any{"msg_type": "text", "content": map[string]string{"text": strings.NewReplacer("<", "＜", ">", "＞").Replace(text)}}
		if secret != "" {
			stamp := strconv.FormatInt(now.Unix(), 10)
			message["timestamp"], message["sign"] = stamp, chatSignature(stamp+"\n"+secret, "")
		}
	case "dingtalk":
		message = map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
		if secret != "" {
			stamp := strconv.FormatInt(now.UnixMilli(), 10)
			query := u.Query()
			query.Set("timestamp", stamp)
			query.Set("sign", chatSignature(secret, stamp+"\n"+secret))
			u.RawQuery = query.Encode()
		}
	case "wecom":
		message = map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
	}
	body := event
	if message != nil {
		if body, err = json.Marshal(message); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid webhook address")
	}
	req.Header.Set("Content-Type", "application/json")
	if message == nil {
		sig := hmac.New(sha256.New, []byte(secret))
		sig.Write(body)
		req.Header.Set("X-Cairn-Signature", "sha256="+hex.EncodeToString(sig.Sum(nil)))
	}
	return req, nil
}

func chatSignature(key, text string) string {
	sig := hmac.New(sha256.New, []byte(key))
	sig.Write([]byte(text))
	return base64.StdEncoding.EncodeToString(sig.Sum(nil))
}

// webhookRefusal reads the answer. Some chats answer 200 to a message they
// refuse and say so only in the body.
func webhookRefusal(req *http.Request, resp *http.Response) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook status %d", resp.StatusCode)
	}
	service := chatService(req.URL)
	if service == "" || service == "slack" {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	var answer struct {
		Code, ErrCode *int64
		Msg, ErrMsg   string
	}
	if err != nil || json.Unmarshal(raw, &answer) != nil {
		return errors.New("unexpected answer from the chat")
	}
	code := answer.Code
	if service != "feishu" {
		code = answer.ErrCode
	}
	if code == nil {
		return errors.New("unexpected answer from the chat")
	}
	if *code != 0 {
		return fmt.Errorf("the chat refused the message: %d %s", *code, preview(answer.Msg+answer.ErrMsg, 160))
	}
	return nil
}
