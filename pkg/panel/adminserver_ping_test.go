package panel

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	"github.com/RSJWY/NativeS3-Bridge/pkg/ping"
	"golang.org/x/crypto/bcrypt"
)

// TestPingEndpointsAnswerWithoutAuth 验证面板两个监听器的 GET /ping 都免凭据
// 可用:admin 监听器无需登录会话,节点控制面监听器无需客户端证书。uptime kuma
// 的关键字校验依赖固定 "pong" 应答。
func TestPingEndpointsAnswerWithoutAuth(t *testing.T) {
	gdb := openTestDB(t)
	key := make([]byte, masterKeyLen)
	for i := range key {
		key[i] = byte(i + 11)
	}
	cipher, err := NewSecretCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte("panel-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("password hash: %v", err)
	}
	cfg := &config.PanelConfig{
		AdminAddr: "127.0.0.1:0",
		WebAdmin: config.WebAdminConfig{
			PasswordHash:      string(passwordHash),
			SessionSecret:     "test-panel-session-secret",
			SessionTTLMinutes: 10,
		},
	}
	hub := NewHub()
	creds := NewPanelCredentialStore(gdb, cipher)
	desired := NewDesiredStateAuthority(gdb, cipher)
	audit := NewAuditor(gdb)
	tasks := NewTaskOrchestrator(gdb, hub, 0)
	transport := NewTransportServer(TransportDeps{DB: gdb, Hub: hub, Cipher: cipher})
	migration := NewMigrationCoordinator(gdb, cipher, desired, audit)
	admin, err := NewAdminServer(AdminServerDeps{
		Config: cfg, DB: gdb, Hub: hub, Creds: creds, Desired: desired,
		Tasks: tasks, Transport: transport, Migration: migration, Audit: audit,
	})
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}

	adminRR := httptest.NewRecorder()
	admin.httpServer.Handler.ServeHTTP(adminRR, httptest.NewRequest(http.MethodGet, ping.Path, nil))
	if adminRR.Code != http.StatusOK {
		t.Fatalf("admin /ping status = %d, body=%s", adminRR.Code, adminRR.Body.String())
	}
	if body := adminRR.Body.String(); body != ping.Body {
		t.Fatalf("admin /ping body = %q, want %q", body, ping.Body)
	}

	agentRR := httptest.NewRecorder()
	transport.Handler().ServeHTTP(agentRR, httptest.NewRequest(http.MethodGet, ping.Path, nil))
	if agentRR.Code != http.StatusOK || agentRR.Body.String() != ping.Body {
		t.Fatalf("transport /ping = %d %q, want 200 %q", agentRR.Code, agentRR.Body.String(), ping.Body)
	}
}
