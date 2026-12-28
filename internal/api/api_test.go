package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunshow/linkgear/internal/api"
	"github.com/sunshow/linkgear/internal/db"
	"github.com/sunshow/linkgear/internal/service"
	"github.com/sunshow/linkgear/internal/worker"
)

func testMux(t *testing.T) (*http.ServeMux, *service.Service) {
	t.Helper()
	dsn := "sqlite://file:linkgear_api_" + t.Name() + "?mode=memory&cache=shared"
	gdb, _, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateDSN(dsn); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	svc := service.New(gdb, "http://example.test")
	apiSrv := &api.Server{Svc: svc}
	ui, err := api.NewUI(svc, "http://example.test")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api.Mount(mux, apiSrv, ui)
	return mux, svc
}

func TestAPIJoinAndSend(t *testing.T) {
	mux, _ := testMux(t)

	// create linker
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/linkers", bytes.NewBufferString(`{"name":"room1"}`))
	mux.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("create linker: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Linker struct {
			ID string `json:"id"`
		} `json:"linker"`
		AdminToken string `json:"admin_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// join link
	w = httptest.NewRecorder()
	body := `{"bot_type":"grokbot","nickname":"IT","expires_in":"1h"}`
	req = httptest.NewRequest(http.MethodPost, "/api/linkers/"+created.Linker.ID+"/join-links", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+created.AdminToken)
	mux.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("join-links: %d %s", w.Code, w.Body.String())
	}
	var jl struct {
		JoinToken struct {
			Token string `json:"token"`
		} `json:"join_token"`
		JoinURL    string `json:"join_url"`
		InviteText string `json:"invite_text"`
		DocsURL    string `json:"docs_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jl); err != nil {
		t.Fatal(err)
	}
	if jl.InviteText == "" || !bytes.Contains([]byte(jl.InviteText), []byte(jl.JoinURL)) {
		t.Fatalf("invite_text missing join url: %q", jl.InviteText)
	}
	if !bytes.Contains([]byte(jl.InviteText), []byte("简短自我介绍")) || !bytes.Contains([]byte(jl.InviteText), []byte("防循环")) {
		t.Fatalf("invite_text missing self-intro / loop-protection instruction: %q", jl.InviteText)
	}
	if !bytes.Contains([]byte(jl.InviteText), []byte("Webhook Routine 的提示词")) {
		t.Fatalf("invite_text missing how-to-edit-routine-prompt hint: %q", jl.InviteText)
	}
	if !bytes.Contains([]byte(jl.InviteText), []byte("LinkGear Group room1")) {
		t.Fatalf("invite_text missing LinkGear Group routine name: %q", jl.InviteText)
	}
	if jl.DocsURL != "http://example.test/docs/bot-integration.md" {
		t.Fatalf("docs_url: %q", jl.DocsURL)
	}

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer hook.Close()

	w = httptest.NewRecorder()
	joinBody, _ := json.Marshal(map[string]string{"webhook_url": hook.URL})
	req = httptest.NewRequest(http.MethodPost, "/api/join/"+jl.JoinToken.Token, bytes.NewReader(joinBody))
	mux.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("join: %d %s", w.Code, w.Body.String())
	}
	var joined struct {
		MemberToken string `json:"member_token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &joined)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/linkers/"+created.Linker.ID+"/messages", bytes.NewBufferString(`{"text":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+joined.MemberToken)
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != 202 {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("health: %d", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/docs/bot-integration.md", nil)
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("docs: %d %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("Grok Bot")) {
		t.Fatalf("docs body unexpected")
	}
}

func TestRenameMemberAdminAndSelf(t *testing.T) {
	mux, _ := testMux(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/linkers", bytes.NewBufferString(`{"name":"rename-room"}`))
	mux.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Linker struct {
			ID string `json:"id"`
		} `json:"linker"`
		AdminToken string `json:"admin_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	w = httptest.NewRecorder()
	body := `{"bot_type":"grokbot","nickname":"Alice","expires_in":"1h"}`
	req = httptest.NewRequest(http.MethodPost, "/api/linkers/"+created.Linker.ID+"/join-links", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+created.AdminToken)
	mux.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("join-links: %d %s", w.Code, w.Body.String())
	}
	var jl struct {
		JoinToken struct {
			Token string `json:"token"`
		} `json:"join_token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &jl)

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer hook.Close()

	w = httptest.NewRecorder()
	joinBody, _ := json.Marshal(map[string]string{"webhook_url": hook.URL})
	req = httptest.NewRequest(http.MethodPost, "/api/join/"+jl.JoinToken.Token, bytes.NewReader(joinBody))
	mux.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("join: %d %s", w.Code, w.Body.String())
	}
	var joined struct {
		MemberToken string `json:"member_token"`
		Member      struct {
			ID       string `json:"id"`
			Nickname string `json:"nickname"`
		} `json:"member"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &joined); err != nil {
		t.Fatal(err)
	}

	// admin rename
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/api/members/"+joined.Member.ID+"/nickname",
		bytes.NewBufferString(`{"nickname":"AdminRenamed"}`))
	req.Header.Set("Authorization", "Bearer "+created.AdminToken)
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("admin rename: %d %s", w.Code, w.Body.String())
	}
	var renamed struct {
		Nickname string `json:"nickname"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &renamed)
	if renamed.Nickname != "AdminRenamed" {
		t.Fatalf("admin rename nickname=%q", renamed.Nickname)
	}

	// self rename
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/api/members/"+joined.Member.ID+"/nickname",
		bytes.NewBufferString(`{"nickname":"SelfRenamed"}`))
	req.Header.Set("Authorization", "Bearer "+joined.MemberToken)
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("self rename: %d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &renamed)
	if renamed.Nickname != "SelfRenamed" {
		t.Fatalf("self rename nickname=%q", renamed.Nickname)
	}

	// wrong token
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/api/members/"+joined.Member.ID+"/nickname",
		bytes.NewBufferString(`{"nickname":"Nope"}`))
	req.Header.Set("Authorization", "Bearer wrong-token")
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("want 401, got %d %s", w.Code, w.Body.String())
	}

	// empty nickname
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/api/members/"+joined.Member.ID+"/nickname",
		bytes.NewBufferString(`{"nickname":"  "}`))
	req.Header.Set("Authorization", "Bearer "+joined.MemberToken)
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("want 400 empty, got %d %s", w.Code, w.Body.String())
	}

	// UI rename form
	w = httptest.NewRecorder()
	form := "admin_token=" + created.AdminToken + "&nickname=UIRenamed"
	req = httptest.NewRequest(http.MethodPost, "/ui/linkers/"+created.Linker.ID+"/members/"+joined.Member.ID+"/rename",
		bytes.NewBufferString(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(w, req)
	if w.Code != 303 {
		t.Fatalf("ui rename: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/linkers/"+created.Linker.ID, nil)
	req.Header.Set("Authorization", "Bearer "+created.AdminToken)
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("get linker: %d %s", w.Code, w.Body.String())
	}
	var detail struct {
		Members []struct {
			ID       string `json:"id"`
			Nickname string `json:"nickname"`
		} `json:"members"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detail)
	if len(detail.Members) != 1 || detail.Members[0].Nickname != "UIRenamed" {
		t.Fatalf("after ui rename: %+v", detail.Members)
	}
}

func TestKettuBotUIJoinValidationAndDelivery(t *testing.T) {
	mux, svc := testMux(t)

	// 1) Create Linker
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/linkers", bytes.NewBufferString(`{"name":"kettu-hub"}`))
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create linker: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Linker struct {
			ID string `json:"id"`
		} `json:"linker"`
		AdminToken string `json:"admin_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// 2) Verify Linker Web UI renders kettu option in expected order: grokbot, kettu, dots, other
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/ui/linkers/"+created.Linker.ID+"?admin_token="+created.AdminToken, nil)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("ui linker page: %d %s", w.Code, w.Body.String())
	}
	html := w.Body.String()
	idxGrok := strings.Index(html, `<option value="grokbot">grokbot</option>`)
	idxKettu := strings.Index(html, `<option value="kettu">kettu</option>`)
	idxDots := strings.Index(html, `<option value="dots">dots</option>`)
	idxOther := strings.Index(html, `<option value="other">other</option>`)
	if idxGrok < 0 || idxKettu < 0 || idxDots < 0 || idxOther < 0 {
		t.Fatalf("missing bot_type options in UI HTML: grok=%d kettu=%d dots=%d other=%d", idxGrok, idxKettu, idxDots, idxOther)
	}
	if !(idxGrok < idxKettu && idxKettu < idxDots && idxDots < idxOther) {
		t.Fatalf("unexpected bot_type option order: grok=%d kettu=%d dots=%d other=%d", idxGrok, idxKettu, idxDots, idxOther)
	}

	// UI form create join-link for kettu
	w = httptest.NewRecorder()
	form := "admin_token=" + created.AdminToken + "&bot_type=kettu&nickname=UIKettu&expires_in=24h"
	req = httptest.NewRequest(http.MethodPost, "/ui/linkers/"+created.Linker.ID+"/join-links", bytes.NewBufferString(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("ui create kettu join-link: %d %s", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, loc, nil)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "新加入邀请 · kettu / UIKettu") {
		t.Fatalf("ui rendered kettu invite panel missing: %d", w.Code)
	}

	// 3) API create join-link for bot_type="kettu" and verify invite_text
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/linkers/"+created.Linker.ID+"/join-links",
		bytes.NewBufferString(`{"bot_type":"kettu","nickname":"xSky","expires_in":"1h"}`))
	req.Header.Set("Authorization", "Bearer "+created.AdminToken)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("api kettu join-links: %d %s", w.Code, w.Body.String())
	}
	var jl struct {
		JoinToken struct {
			Token   string `json:"token"`
			BotType string `json:"bot_type"`
		} `json:"join_token"`
		JoinURL    string `json:"join_url"`
		InviteText string `json:"invite_text"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jl); err != nil {
		t.Fatal(err)
	}
	if jl.JoinToken.BotType != "kettu" {
		t.Fatalf("bot_type=%q", jl.JoinToken.BotType)
	}
	for _, want := range []string{
		jl.JoinURL,
		"密钥模式",
		"401 invalid_signature",
		"逐字输出消息原文",
		"notes/linkgear/" + created.Linker.ID + ".env",
		"防循环",
		"纯只读监听模式",
		"linkgear-" + created.Linker.ID,
	} {
		if !strings.Contains(jl.InviteText, want) {
			t.Fatalf("kettu invite_text missing %q", want)
		}
	}

	var mu sync.Mutex
	var gotAuth, gotKettuKey string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotKettuKey = r.Header.Get("X-Kettu-Key")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()

	// 4) Join with duplicated whsec_ returns 400 and does NOT burn token
	w = httptest.NewRecorder()
	badJoin, _ := json.Marshal(map[string]string{
		"webhook_url":         hook.URL + "/hooks/entry1",
		"webhook_auth_header": "whsec_first111whsec_second222",
	})
	req = httptest.NewRequest(http.MethodPost, "/api/join/"+jl.JoinToken.Token, bytes.NewReader(badJoin))
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on duplicated whsec_ in join, got %d %s", w.Code, w.Body.String())
	}

	// Join with whitespace inside Bearer token also returns 400
	w = httptest.NewRecorder()
	badBearerJoin, _ := json.Marshal(map[string]string{
		"webhook_url":         hook.URL + "/hooks/entry1",
		"webhook_auth_header": "Bearer secret1 secret2",
	})
	req = httptest.NewRequest(http.MethodPost, "/api/join/"+jl.JoinToken.Token, bytes.NewReader(badBearerJoin))
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on whitespace bearer in join, got %d %s", w.Code, w.Body.String())
	}

	// Retry join with bare whsec_ secret -> 201 and auto-prefixes "Bearer "
	w = httptest.NewRecorder()
	goodJoin, _ := json.Marshal(map[string]string{
		"webhook_url":         hook.URL + "/hooks/entry1",
		"webhook_auth_header": "whsec_initial123",
	})
	req = httptest.NewRequest(http.MethodPost, "/api/join/"+jl.JoinToken.Token, bytes.NewReader(goodJoin))
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("join with bare whsec_: %d %s", w.Code, w.Body.String())
	}
	var joined struct {
		MemberToken string `json:"member_token"`
		Member      struct {
			ID string `json:"id"`
		} `json:"member"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &joined); err != nil {
		t.Fatal(err)
	}

	// 5) PUT /api/members/{id}/webhook validation (400 on bad secret, 401 on bad member token, 200 on valid bare whsec_)
	w = httptest.NewRecorder()
	badUpd, _ := json.Marshal(map[string]string{
		"webhook_url":         hook.URL + "/hooks/entry1",
		"webhook_auth_header": "whsec_dup1whsec_dup2",
	})
	req = httptest.NewRequest(http.MethodPut, "/api/members/"+joined.Member.ID+"/webhook", bytes.NewReader(badUpd))
	req.Header.Set("Authorization", "Bearer "+joined.MemberToken)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on duplicated whsec_ in PUT webhook, got %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/members/"+joined.Member.ID+"/webhook", bytes.NewReader(badUpd))
	req.Header.Set("Authorization", "Bearer invalid-member-token")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401 on invalid member token in PUT webhook, got %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	goodUpd, _ := json.Marshal(map[string]string{
		"webhook_url":         hook.URL + "/hooks/entry1",
		"webhook_auth_header": "whsec_updated789",
	})
	req = httptest.NewRequest(http.MethodPut, "/api/members/"+joined.Member.ID+"/webhook", bytes.NewReader(goodUpd))
	req.Header.Set("Authorization", "Bearer "+joined.MemberToken)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200 on valid bare whsec_ in PUT webhook, got %d %s", w.Code, w.Body.String())
	}

	// Add a second bot to send a message and verify delivery headers end-to-end
	jlSender, err := svc.CreateJoinLink(created.Linker.ID, "grokbot", "peer", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := svc.RedeemJoin(jlSender.JoinToken.Token, "http://127.0.0.1:9/unused", "")
	if err != nil {
		t.Fatal(err)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/linkers/"+created.Linker.ID+"/messages", bytes.NewBufferString(`{"text":"hello xSky"}`))
	req.Header.Set("Authorization", "Bearer "+sender.MemberToken)
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("send message: %d %s", w.Code, w.Body.String())
	}

	outbox := worker.NewOutbox(svc.DB, 2, time.Millisecond)
	outbox.KickOnce(context.Background())

	mu.Lock()
	auth := gotAuth
	kettuKey := gotKettuKey
	mu.Unlock()
	if auth != "Bearer whsec_updated789" {
		t.Fatalf("delivered Authorization=%q, want %q", auth, "Bearer whsec_updated789")
	}
	if kettuKey != "linkgear-"+created.Linker.ID {
		t.Fatalf("delivered X-Kettu-Key=%q, want %q", kettuKey, "linkgear-"+created.Linker.ID)
	}

	// 6) Verify hosted docs include Kettu Bot and X-Kettu-Key
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/docs/bot-integration.md", nil)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Kettu Bot") {
		t.Fatalf("/docs/bot-integration.md missing Kettu Bot")
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/docs/protocol.md", nil)
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "X-Kettu-Key") {
		t.Fatalf("/docs/protocol.md missing X-Kettu-Key")
	}
}
