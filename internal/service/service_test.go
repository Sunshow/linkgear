package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunshow/linkgear/internal/db"
	"github.com/sunshow/linkgear/internal/models"
	"github.com/sunshow/linkgear/internal/service"
	"github.com/sunshow/linkgear/internal/worker"
)

func setup(t *testing.T) *service.Service {
	t.Helper()
	// unique memory db per test
	dsn := "sqlite://file:linkgear_test_" + t.Name() + "?mode=memory&cache=shared"
	gdb, _, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.MigrateDSN(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("sqldb: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return service.New(gdb, "http://localhost:8080")
}

func TestCreateJoinSendFanout(t *testing.T) {
	svc := setup(t)

	created, err := svc.CreateLinker("test-room")
	if err != nil {
		t.Fatal(err)
	}

	jlA, err := svc.CreateJoinLink(created.Linker.ID, models.BotTypeGrokBot, "bot-a", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	jlB, err := svc.CreateJoinLink(created.Linker.ID, models.BotTypeGrokBot, "bot-b", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	var gotMu sync.Mutex
	var gotBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotMu.Lock()
		gotBodies = append(gotBodies, string(b))
		gotMu.Unlock()
		if r.Header.Get("Authorization") != "Bearer webhook-secret-b" {
			t.Errorf("missing/wrong auth: %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`ok`))
	}))
	defer srv.Close()

	a, err := svc.RedeemJoin(jlA.JoinToken.Token, "http://127.0.0.1:9/unused", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.RedeemJoin(jlB.JoinToken.Token, srv.URL, "Bearer webhook-secret-b")
	if err != nil {
		t.Fatal(err)
	}

	// reuse token should fail
	if _, err := svc.RedeemJoin(jlA.JoinToken.Token, "http://x", ""); err == nil {
		t.Fatal("expected token used error")
	}

	res, err := svc.SendMessage(created.Linker.ID, a.MemberToken, service.SendMessageInput{
		Text: "hello from a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deliveries) != 1 {
		t.Fatalf("want 1 delivery, got %d", len(res.Deliveries))
	}

	outbox := worker.NewOutbox(svc.DB, 2, time.Millisecond)
	outbox.KickOnce(context.Background())

	deadline := time.Now().Add(2 * time.Second)
	for {
		gotMu.Lock()
		n := len(gotBodies)
		gotMu.Unlock()
		if n >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
		outbox.KickOnce(context.Background())
	}
	gotMu.Lock()
	defer gotMu.Unlock()
	if len(gotBodies) != 1 {
		t.Fatalf("want 1 webhook POST, got %d", len(gotBodies))
	}
	var env worker.Envelope
	if err := json.Unmarshal([]byte(gotBodies[0]), &env); err != nil {
		t.Fatal(err)
	}
	if env.From.Nickname != "bot-a" {
		t.Fatalf("from=%s", env.From.Nickname)
	}
	if env.LinkerID != created.Linker.ID {
		t.Fatalf("linker_id mismatch")
	}

	members, err := svc.ListMembers(created.Linker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 {
		t.Fatalf("members=%d", len(members))
	}
	var bMember *models.Member
	for i := range members {
		if members[i].ID == b.Member.ID {
			bMember = &members[i]
		}
	}
	if bMember == nil || bMember.LastDeliverOKAt == nil {
		t.Fatalf("bot-b should have last_deliver_ok_at set: %+v", bMember)
	}
}

func TestInvalidBotType(t *testing.T) {
	svc := setup(t)
	c, err := svc.CreateLinker("x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateJoinLink(c.Linker.ID, "chatgpt", "n", time.Hour); err == nil {
		t.Fatal("expected invalid bot type")
	}
}

func TestAdminAuth(t *testing.T) {
	svc := setup(t)
	c, err := svc.CreateLinker("x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequireAdmin(c.Linker.ID, "wrong"); err == nil {
		t.Fatal("expected unauthorized")
	}
	if _, err := svc.RequireAdmin(c.Linker.ID, c.AdminToken); err != nil {
		t.Fatal(err)
	}
}

func TestRenameMember(t *testing.T) {
	svc := setup(t)
	c, err := svc.CreateLinker("room")
	if err != nil {
		t.Fatal(err)
	}
	jl, err := svc.CreateJoinLink(c.Linker.ID, models.BotTypeGrokBot, "old-name", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := svc.RedeemJoin(jl.JoinToken.Token, "http://127.0.0.1:9/hook", "")
	if err != nil {
		t.Fatal(err)
	}

	updated, err := svc.RenameMember(joined.Member.ID, "  new-name  ")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Nickname != "new-name" {
		t.Fatalf("nickname=%q", updated.Nickname)
	}
	got, err := svc.GetMember(joined.Member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Nickname != "new-name" {
		t.Fatalf("persisted nickname=%q", got.Nickname)
	}

	if _, err := svc.RenameMember(joined.Member.ID, "   "); err == nil {
		t.Fatal("expected empty nickname error")
	}
	long := strings.Repeat("啊", service.MaxNicknameLen+1)
	if _, err := svc.RenameMember(joined.Member.ID, long); err == nil {
		t.Fatal("expected too-long nickname error")
	}
	if _, err := svc.RenameMember("missing-id", "x"); err == nil {
		t.Fatal("expected not found")
	}
}

func TestKettuJoinLinkAndInviteText(t *testing.T) {
	svc := setup(t)
	created, err := svc.CreateLinker("kettu-room")
	if err != nil {
		t.Fatal(err)
	}

	jl, err := svc.CreateJoinLink(created.Linker.ID, " Kettu ", "xSky", time.Hour)
	if err != nil {
		t.Fatalf("CreateJoinLink kettu: %v", err)
	}
	if jl.JoinToken.BotType != models.BotTypeKettu {
		t.Fatalf("bot_type=%q, want %q", jl.JoinToken.BotType, models.BotTypeKettu)
	}

	for _, want := range []string{
		jl.JoinURL,
		"LinkGear Group kettu-room",
		"密钥模式",
		"401 invalid_signature",
		"逐字输出消息原文",
		"notes/linkgear/" + created.Linker.ID + ".env",
		"chmod 600",
		"防死循环",
		"防循环",
		"纯只读监听模式",
		"linkgear-" + created.Linker.ID,
		"设置 › 通知 › 提醒我 › Bot 工作会话",
	} {
		if !strings.Contains(jl.InviteText, want) {
			t.Fatalf("kettu invite_text missing %q:\n%s", want, jl.InviteText)
		}
	}
}

func TestNormalizeWebhookAuthHeaderAndRedeemUpdate(t *testing.T) {
	cases := []struct {
		name    string
		botType string
		in      string
		want    string
		wantErr bool
	}{
		{name: "empty", botType: models.BotTypeKettu, in: "", want: ""},
		{name: "spaces_only", botType: models.BotTypeKettu, in: "   ", want: ""},
		{name: "bare_whsec_kettu", botType: models.BotTypeKettu, in: "whsec_abc123", want: "Bearer whsec_abc123"},
		{name: "bare_whsec_grokbot", botType: models.BotTypeGrokBot, in: "  whsec_abc123  ", want: "Bearer whsec_abc123"},
		{name: "bearer_whsec", botType: models.BotTypeKettu, in: "Bearer whsec_abc123", want: "Bearer whsec_abc123"},
		{name: "lowercase_bearer", botType: models.BotTypeGrokBot, in: "bearer tok_xyz", want: "Bearer tok_xyz"},
		{name: "kettu_bare_custom_secret", botType: models.BotTypeKettu, in: "my-raw-secret-1", want: "Bearer my-raw-secret-1"},
		{name: "kettu_custom_scheme", botType: models.BotTypeKettu, in: "Key custom-1", want: "Key custom-1"},
		{name: "concatenated_whsec", botType: models.BotTypeKettu, in: "whsec_aaa111whsec_bbb222", wantErr: true},
		{name: "bearer_concatenated_whsec", botType: models.BotTypeGrokBot, in: "Bearer whsec_aaa111whsec_bbb222", wantErr: true},
		{name: "space_separated_whsec", botType: models.BotTypeKettu, in: "whsec_aaa111 whsec_bbb222", wantErr: true},
		{name: "whsec_with_trailing_word", botType: models.BotTypeKettu, in: "whsec_aaa111 extra", wantErr: true},
		{name: "bearer_with_internal_space", botType: models.BotTypeGrokBot, in: "Bearer tok1 tok2", wantErr: true},
		{name: "bearer_with_double_space", botType: models.BotTypeKettu, in: "Bearer  tok1", wantErr: true},
		{name: "bare_bearer_keyword", botType: models.BotTypeKettu, in: "Bearer", wantErr: true},
		{name: "newline_injection", botType: models.BotTypeKettu, in: "whsec_abc\nX-Evil: 1", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := service.NormalizeWebhookAuthHeader(tc.botType, tc.in)
			if tc.wantErr {
				if !errors.Is(err, service.ErrBadRequest) {
					t.Fatalf("NormalizeWebhookAuthHeader(%q, %q) err=%v, want ErrBadRequest", tc.botType, tc.in, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	svc := setup(t)
	created, err := svc.CreateLinker("auth-room")
	if err != nil {
		t.Fatal(err)
	}
	jl, err := svc.CreateJoinLink(created.Linker.ID, models.BotTypeKettu, "kettu-bot", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Bad header must return ErrBadRequest and NOT consume the one-time join token.
	if _, err := svc.RedeemJoin(jl.JoinToken.Token, "https://kettu.example/hooks/1", "whsec_111whsec_222"); !errors.Is(err, service.ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest on concatenated whsec_, got %v", err)
	}

	// Retry with valid bare whsec_ secret using the same join token.
	joined, err := svc.RedeemJoin(jl.JoinToken.Token, "https://kettu.example/hooks/1", "whsec_good123")
	if err != nil {
		t.Fatalf("RedeemJoin retry after bad header failed: %v", err)
	}
	if joined.Member.WebhookAuthHeader != "Bearer whsec_good123" {
		t.Fatalf("WebhookAuthHeader=%q, want %q", joined.Member.WebhookAuthHeader, "Bearer whsec_good123")
	}

	// UpdateWebhook rejects concatenated whsec_ and whitespace in Bearer token.
	if _, err := svc.UpdateWebhook(joined.Member.ID, joined.MemberToken, "https://kettu.example/hooks/1", "whsec_a1whsec_b2"); !errors.Is(err, service.ErrBadRequest) {
		t.Fatalf("UpdateWebhook concatenated whsec_ err=%v, want ErrBadRequest", err)
	}
	if _, err := svc.UpdateWebhook(joined.Member.ID, joined.MemberToken, "https://kettu.example/hooks/1", "Bearer tok1 tok2"); !errors.Is(err, service.ErrBadRequest) {
		t.Fatalf("UpdateWebhook space in bearer err=%v, want ErrBadRequest", err)
	}

	// UpdateWebhook auto-completes bare whsec_ and persists it.
	upd, err := svc.UpdateWebhook(joined.Member.ID, joined.MemberToken, "https://kettu.example/hooks/2", "whsec_rotated456")
	if err != nil {
		t.Fatalf("UpdateWebhook valid bare whsec_: %v", err)
	}
	if upd.WebhookAuthHeader != "Bearer whsec_rotated456" {
		t.Fatalf("updated WebhookAuthHeader=%q", upd.WebhookAuthHeader)
	}
	persisted, err := svc.GetMember(joined.Member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.WebhookAuthHeader != "Bearer whsec_rotated456" {
		t.Fatalf("persisted WebhookAuthHeader=%q", persisted.WebhookAuthHeader)
	}
}

func TestOutboxKettuKeyHeader(t *testing.T) {
	svc := setup(t)
	created, err := svc.CreateLinker("kettu-fanout")
	if err != nil {
		t.Fatal(err)
	}

	jlSender, err := svc.CreateJoinLink(created.Linker.ID, models.BotTypeGrokBot, "sender", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	jlDefaultKey, err := svc.CreateJoinLink(created.Linker.ID, models.BotTypeKettu, "kettu-default", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	jlCustomKey, err := svc.CreateJoinLink(created.Linker.ID, models.BotTypeKettu, "kettu-custom", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	type capturedReq struct {
		auth      string
		kettuKeys []string
		rawQuery  string
	}
	var mu sync.Mutex
	got := map[string]capturedReq{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = capturedReq{
			auth:      r.Header.Get("Authorization"),
			kettuKeys: append([]string(nil), r.Header.Values("X-Kettu-Key")...),
			rawQuery:  r.URL.RawQuery,
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sender, err := svc.RedeemJoin(jlSender.JoinToken.Token, "http://127.0.0.1:9/unused", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RedeemJoin(jlDefaultKey.JoinToken.Token, srv.URL+"/hooks/default", "whsec_default_secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RedeemJoin(jlCustomKey.JoinToken.Token, srv.URL+"/hooks/custom?kettu_key=custom", "raw_kettu_secret"); err != nil {
		t.Fatal(err)
	}

	res, err := svc.SendMessage(created.Linker.ID, sender.MemberToken, service.SendMessageInput{
		Text: "hello kettu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deliveries) != 2 {
		t.Fatalf("want 2 deliveries, got %d", len(res.Deliveries))
	}

	outbox := worker.NewOutbox(svc.DB, 2, time.Millisecond)
	outbox.KickOnce(context.Background())

	mu.Lock()
	defer mu.Unlock()

	defReq, ok := got["/hooks/default"]
	if !ok {
		t.Fatalf("default kettu webhook did not receive delivery")
	}
	wantKey := "linkgear-" + created.Linker.ID
	if len(defReq.kettuKeys) != 1 || defReq.kettuKeys[0] != wantKey {
		t.Fatalf("default webhook X-Kettu-Key=%v, want [%q]", defReq.kettuKeys, wantKey)
	}
	if defReq.auth != "Bearer whsec_default_secret" {
		t.Fatalf("default webhook Authorization=%q", defReq.auth)
	}

	custReq, ok := got["/hooks/custom"]
	if !ok {
		t.Fatalf("custom kettu webhook did not receive delivery")
	}
	if len(custReq.kettuKeys) != 0 {
		t.Fatalf("custom ?kettu_key=custom must not send X-Kettu-Key header, got %v", custReq.kettuKeys)
	}
	if custReq.rawQuery != "kettu_key=custom" {
		t.Fatalf("custom rawQuery=%q", custReq.rawQuery)
	}
	if custReq.auth != "Bearer raw_kettu_secret" {
		t.Fatalf("custom webhook Authorization=%q", custReq.auth)
	}
}
