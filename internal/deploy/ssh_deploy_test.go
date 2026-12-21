package deploy

// ssh_deploy_test.go — тесты Шага 28 (Zero-Mock: реальная ФС в t.TempDir,
// in-process SSH-сервер для проверки known_hosts; без моков-библиотек).

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestGenerateNginxConfig_Valid(t *testing.T) {
	cfg, err := GenerateNginxConfig(NginxOptions{Domain: "Example.COM/"})
	if err != nil {
		t.Fatalf("генерация: %v", err)
	}
	for _, want := range []string{
		"server_name example.com;",
		"root /var/www/example.com/current;",
		`add_header X-Frame-Options "SAMEORIGIN" always;`,
		`add_header X-Content-Type-Options "nosniff" always;`,
		"limit_req_zone $binary_remote_addr zone=sf_forms_example_com:10m rate=6r/m;",
		"location /api/forms/ {",
		"limit_req zone=sf_forms_example_com burst=10 nodelay;",
		"proxy_pass http://127.0.0.1:8790;",
		"expires 30d;",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("конфиг не содержит %q", want)
		}
	}
	cfg, err = GenerateNginxConfig(NginxOptions{Domain: "a.ru", FormdUpstream: "10.0.0.2:9000"})
	if err != nil || !strings.Contains(cfg, "proxy_pass http://10.0.0.2:9000;") {
		t.Fatalf("кастомный upstream: %v / %s", err, cfg)
	}
}

func TestGenerateNginxConfig_Injections(t *testing.T) {
	badDomains := []string{
		"example.com; rm -rf /",
		"evil\nserver { listen 9996; }",
		"a.com/x", `a.com\x`, "", "  ", "домен.рф",
	}
	for _, d := range badDomains {
		if _, err := GenerateNginxConfig(NginxOptions{Domain: d}); err == nil {
			t.Errorf("домен %q должен быть отклонён", d)
		}
	}
	badUpstreams := []string{
		"127.0.0.1:8790; evil", "127.0.0.1:8790\n}", "1.2.3.4:99999",
		"1.2.3.4:0", "host with space:80", "a/b:80",
	}
	for _, u := range badUpstreams {
		if _, err := GenerateNginxConfig(NginxOptions{Domain: "ok.ru", FormdUpstream: u}); err == nil {
			t.Errorf("upstream %q должен быть отклонён", u)
		}
	}
}

func TestNewDeployer_RootValidation(t *testing.T) {
	for _, root := range []string{"/var/www/../etc", "relative/path", "/var/www/evil;id"} {
		if _, err := NewDeployer(DeployOptions{Domain: "ok.ru", RemoteRoot: root}); err == nil {
			t.Errorf("RemoteRoot %q должен быть отклонён", root)
		}
	}
	if _, err := NewDeployer(DeployOptions{Domain: "ok;rm -rf /"}); err == nil {
		t.Errorf("домен с инъекцией должен быть отклонён")
	}
	// Инъекция в CertbotEmail (shell-команда certbot) — отказ на валидации.
	for _, email := range []string{"a@b.c; id", "x@y.z\nrm -rf /", "not-an-email"} {
		if _, err := NewDeployer(DeployOptions{Domain: "ok.ru", CertbotEmail: email}); err == nil {
			t.Errorf("CertbotEmail %q должен быть отклонён", email)
		}
	}
}

// --- in-process SSH-сервер: строгость known_hosts ---

func startTestSSH(t *testing.T, signer ssh.Signer) string {
	t.Helper()
	cfg := &ssh.ServerConfig{}
	cfg.AddHostKey(signer)
	// Тестовый сервер принимает любую клиентскую публичную ключ-аутентификацию.
	cfg.PublicKeyCallback = func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return &ssh.Permissions{}, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					conn.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					go func(nc ssh.NewChannel) {
						ch, requests, err := nc.Accept()
						if err != nil {
							return
						}
						defer ch.Close()
						for r := range requests {
							if r.Type != "exec" {
								continue
							}
							var m struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &m)
							if strings.Contains(m.Command, "echo hi") {
								ch.Write([]byte("hi\n"))
							}
							buf, _ := json.Marshal(struct{ Status uint32 }{0})
							_, _ = ch.SendRequest("exit-status", false, buf)
							return
						}
					}(nc)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestDialSSH_StrictHostKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("RSA: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	addr := startTestSSH(t, signer)

	dir := t.TempDir()
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	identFile := filepath.Join(dir, "id_test")
	if err := os.WriteFile(identFile, pemBytes, 0o600); err != nil {
		t.Fatalf("ident: %v", err)
	}
	pubLine := string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	h, p, _ := net.SplitHostPort(addr)
	addrLine := "[" + h + "]:" + p

	// 1. Верный known_hosts — соединение устанавливается.
	goodKH := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(goodKH, []byte(addrLine+" "+pubLine), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := dialSSH(DeployOptions{Host: "u@" + addr, IdentityFile: identFile, KnownHostsFile: goodKH})
	if err != nil {
		t.Fatalf("строгий known_hosts должен принять верный ключ: %v", err)
	}
	c.Close()

	// 2. Нет файла known_hosts — отказ (InsecureIgnoreHostKey не используется).
	if _, err := dialSSH(DeployOptions{Host: "u@" + addr, IdentityFile: identFile, KnownHostsFile: filepath.Join(dir, "missing")}); err == nil {
		t.Errorf("отсутствие known_hosts должно быть ошибкой")
	}

	// 3. Чужой (но валидный) ключ в known_hosts — отказ.
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("RSA2: %v", err)
	}
	badKH := filepath.Join(dir, "bad_known_hosts")
	otherPub, pErr := ssh.NewPublicKey(otherKey.Public())
	if pErr != nil {
		t.Fatalf("other pub: %v", pErr)
	}
	if err := os.WriteFile(badKH, []byte(addrLine+" "+string(ssh.MarshalAuthorizedKey(otherPub))), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dialSSH(DeployOptions{Host: "u@" + addr, IdentityFile: identFile, KnownHostsFile: badKH}); err == nil {
		t.Errorf("чужой ключ хоста должен отклоняться")
	}
}

// TestNoInsecureIgnoreHostKey — статический страж: в исходниках пакета
// упоминание InsecureIgnoreHostKey отсутствует (кроме этого теста).
func TestNoInsecureIgnoreHostKey(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if f == "ssh_deploy_test.go" {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if strings.Contains(string(data), "InsecureIgnoreHostKey") {
			t.Errorf("%s: запрещённый InsecureIgnoreHostKey", f)
		}
	}
}

// --- локальная файловая система как Remote (реальные файлы, без моков) ---

type localRemote struct {
	sandbox   string
	runs      []string
	failNGINX bool
}

func (r *localRemote) lp(p string) string {
	return filepath.Join(r.sandbox, strings.TrimPrefix(p, "/"))
}

func (r *localRemote) Run(cmd string) error {
	r.runs = append(r.runs, cmd)
	if cmd == "nginx -t" && r.failNGINX {
		return fmt.Errorf("nginx: [emerg] test failed")
	}
	return nil
}

func (r *localRemote) PutFile(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(r.lp(p)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(r.lp(p), data, 0o644)
}

func (r *localRemote) MkdirAll(p string) error { return os.MkdirAll(r.lp(p), 0o755) }

func (r *localRemote) Symlink(target, link string) error {
	tmp := r.lp(link) + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(r.lp(target), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, r.lp(link))
}

func (r *localRemote) Readlink(link string) (string, error) {
	tgt, err := os.Readlink(r.lp(link))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil // симлинка нет — штатная ситуация
		}
		return "", err // прочие ошибки — наверх (транспорт не глотаем)
	}
	// Обратное отображение: логический удалённый путь (как у реального readlink).
	return "/" + strings.TrimPrefix(filepath.ToSlash(tgt), r.sandbox+"/"), nil
}

func (r *localRemote) RemoveAll(p string) error { return os.RemoveAll(r.lp(p)) }

func (r *localRemote) ListDir(p string) ([]string, error) {
	ents, err := os.ReadDir(r.lp(p))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, nil
}

func TestDeploy_SymlinkRotationAndRollback(t *testing.T) {
	sandbox := t.TempDir()
	siteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(siteDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "assets", "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	remote := &localRemote{sandbox: sandbox}
	dep, err := NewDeployer(DeployOptions{
		Domain:   "example.com",
		Remote:   remote,
		Now:      func() time.Time { return now },
		LookupIP: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("1.2.3.4")}, nil },
	})
	if err != nil {
		t.Fatalf("deployer: %v", err)
	}

	// Релиз 1: файлы, конфиг, порядок команд, симлинк.
	res, err := dep.Deploy(context.Background(), siteDir)
	if err != nil {
		t.Fatalf("deploy1: %v", err)
	}
	if !strings.HasPrefix(path.Base(res.ReleaseDir), "20260101-100000-") {
		t.Errorf("имя релиза: %s", res.ReleaseDir)
	}
	relLocal := filepath.Join(sandbox, strings.TrimPrefix(res.ReleaseDir, "/"))
	if data, err := os.ReadFile(filepath.Join(relLocal, "assets/style.css")); err != nil || string(data) != "body{}" {
		t.Errorf("файл релиза не выложен: %v %q", err, data)
	}
	if _, err := os.Stat(filepath.Join(relLocal, releaseCompleteMarker)); err != nil {
		t.Errorf("маркер завершённости релиза не записан: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sandbox, "var/www/example.com/nginx.conf")); err != nil {
		t.Errorf("nginx.conf не записан: %v", err)
	}
	joined := strings.Join(remote.runs, ";")
	if !strings.Contains(joined, "nginx -t") || !strings.Contains(joined, "certbot --nginx -d example.com") {
		t.Errorf("порядок команд нарушен: %v", remote.runs)
	}
	tgt, _ := remote.Readlink("/var/www/example.com/current")
	if tgt != res.ReleaseDir {
		t.Errorf("current → %s, ждали %s", tgt, res.ReleaseDir)
	}

	// Релиз 2: PrevTarget — предыдущий релиз.
	now = now.Add(time.Hour)
	remote.runs = nil
	res2, err := dep.Deploy(context.Background(), siteDir)
	if err != nil {
		t.Fatalf("deploy2: %v", err)
	}
	if res2.PrevTarget != res.ReleaseDir {
		t.Errorf("PrevTarget = %s, ждали %s", res2.PrevTarget, res.ReleaseDir)
	}

	// Rollback → релиз 1.
	back, err := dep.Rollback()
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if back != res.ReleaseDir {
		t.Errorf("rollback → %s, ждали %s", back, res.ReleaseDir)
	}
	tgt, _ = remote.Readlink("/var/www/example.com/current")
	if tgt != res.ReleaseDir {
		t.Errorf("после rollback current → %s", tgt)
	}

	// Провал DNS A: откат current, новый релиз удалён, certbot не вызывался.
	now = now.Add(time.Hour)
	remote.runs = nil
	dep.opts.LookupIP = func(context.Context, string) ([]net.IP, error) { return nil, nil }
	if _, err := dep.Deploy(context.Background(), siteDir); err == nil {
		t.Fatalf("пустой DNS должен быть ошибкой")
	}
	if hasReleaseWithPrefix(sandbox, "20260101-120000-") {
		t.Errorf("релиз при провале DNS должен быть удалён")
	}
	tgt, _ = remote.Readlink("/var/www/example.com/current")
	if tgt != res.ReleaseDir {
		t.Errorf("после провала DNS current → %s, ждали откат на %s", tgt, res.ReleaseDir)
	}
	if strings.Contains(strings.Join(remote.runs, ";"), "certbot") {
		t.Errorf("certbot не должен вызываться при провале DNS: %v", remote.runs)
	}

	// Провал nginx -t: релиз удалён, current не тронут.
	remote.failNGINX = true
	remote.runs = nil
	if _, err := dep.Deploy(context.Background(), siteDir); err == nil {
		t.Fatalf("провал nginx -t должен быть ошибкой")
	}
	if hasReleaseWithPrefix(sandbox, "20260101-130000-") {
		t.Errorf("релиз при провале nginx -t должен быть удалён")
	}
	tgt, _ = remote.Readlink("/var/www/example.com/current")
	if tgt != res.ReleaseDir {
		t.Errorf("current изменился при провале nginx -t: %s", tgt)
	}
}

// hasReleaseWithPrefix — есть ли в releases/ каталог с данным префиксом имени.
func hasReleaseWithPrefix(sandbox, prefix string) bool {
	ents, err := os.ReadDir(filepath.Join(sandbox, "var/www/example.com/releases"))
	if err != nil {
		return false
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			return true
		}
	}
	return false
}

func TestDeploy_RollbackNoReleases(t *testing.T) {
	sandbox := t.TempDir()
	siteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	remote := &localRemote{sandbox: sandbox}
	dep, err := NewDeployer(DeployOptions{
		Domain: "example.com", Remote: remote,
		LookupIP: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("9.9.9.9")}, nil },
	})
	if err != nil {
		t.Fatalf("deployer: %v", err)
	}
	if _, err := dep.Deploy(context.Background(), siteDir); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	remote.RemoveAll("/var/www/example.com/releases")
	if _, err := dep.Rollback(); err == nil {
		t.Errorf("откат без релизов должен быть ошибкой")
	}
}
