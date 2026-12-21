package deploy

// ssh_deploy.go — безопасный SSH-деплой (Шаг 28): выкладка релиза в
// /var/www/<domain>/releases/<timestamp>/, СТРОГАЯ проверка ключа хоста через
// known_hosts (небезопасный callback игнорирования ключа хоста запрещён
// и нигде не используется),
// nginx -t до переключения трафика, атомарный симлинк current и Rollback на
// предыдущий релиз, проверка DNS A-записи домена перед certbot --nginx.
// Чистый Go (CGO_ENABLED=0): только stdlib + golang.org/x/crypto/ssh.

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"math/rand"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Remote — абстракция удалённого исполнения (инъекция для тестов):
// команды — через оболочку, файлы — напрямую. Реализации: sshRemote (реальный
// сервер) и локальная файловая система в тестах (real-FS, без моков).
type Remote interface {
	Run(cmd string) error
	PutFile(p string, data []byte) error
	MkdirAll(p string) error
	// Symlink — АТОМНОЕ переключение: ln -s <target> <link>.tmp && mv -T.
	Symlink(target, link string) error
	// Readlink — цель симлинка; "" если симлинк отсутствует.
	Readlink(link string) (string, error)
	RemoveAll(p string) error
	ListDir(p string) ([]string, error)
}

// DeployOptions — параметры выкладки.
type DeployOptions struct {
	// Domain — канонический домен (правила normalizeDomain).
	Domain string
	// Host — user@host[:port] (порт по умолчанию 22).
	Host string
	// IdentityFile — приватный ключ; пусто → ~/.ssh/id_ed25519 либо id_rsa.
	IdentityFile string
	// KnownHostsFile — файл ключей хостов; пусто → ~/.ssh/known_hosts.
	// Файл ОБЯЗАТЕЛЕН: отсутствие/битый файл — ошибка (строгая проверка).
	KnownHostsFile string
	// RemoteRoot — корень sites-каталога; пусто → /var/www/<domain>.
	RemoteRoot string
	// FormdUpstream — host:port siteforge-formd для nginx-конфига.
	FormdUpstream string
	// CertbotEmail — email для certbot --nginx (пусто → без --agree-tos/-m).
	CertbotEmail string
	// LookupIP — DNS-резолвер A-записи (инъекция для тестов);
	// пусто → net.DefaultResolver.LookupIP(ip4).
	LookupIP func(ctx context.Context, domain string) ([]net.IP, error)
	// Remote — готовый удалённый клиент (инъекция для тестов);
	// пусто → реальное SSH-соединение при Deploy.
	Remote Remote
	// Now — источник времени для имени релиза (инъекция для тестов).
	Now func() time.Time
}

// DeployResult — результат выкладки.
type DeployResult struct {
	ReleaseDir string
	// PrevTarget — на что указывал current до переключения ("" — не существовал).
	PrevTarget string
	CertbotRan bool
}

// releaseCompleteMarker — маркер завершённости релиза: Rollback берёт только
// релизы с маркером (частично закачанные релизы не переключаются).
const releaseCompleteMarker = ".sf-release-complete"

// emailRe — строгая валидация CertbotEmail (защита от инъекций в shell-команду).
var emailRe = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)

// Deployer — выкатчик релизов под домен.
type Deployer struct {
	opts   DeployOptions
	domain string
	root   string
	remote Remote
}

// NewDeployer валидирует домен и корень (защита от инъекций в пути/команды).
func NewDeployer(opts DeployOptions) (*Deployer, error) {
	domain, err := normalizeDomain(opts.Domain)
	if err != nil {
		return nil, err
	}
	root := opts.RemoteRoot
	if root == "" {
		root = "/var/www/" + domain
	} else {
		if !strings.HasPrefix(root, "/") {
			return nil, fmt.Errorf("deploy: RemoteRoot должен быть абсолютным: %q", root)
		}
		for _, seg := range strings.Split(root, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("deploy: RemoteRoot содержит ..: %q", root)
			}
			for _, c := range seg {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
					return nil, fmt.Errorf("deploy: недопустимый символ в RemoteRoot: %q", root)
				}
			}
		}
	}
	if opts.CertbotEmail != "" && !emailRe.MatchString(opts.CertbotEmail) {
		return nil, fmt.Errorf("deploy: невалидный CertbotEmail %q", opts.CertbotEmail)
	}
	return &Deployer{opts: opts, domain: domain, root: root, remote: opts.Remote}, nil
}

func (d *Deployer) releaseName() string {
	now := time.Now
	if d.opts.Now != nil {
		now = d.opts.Now
	}
	// Случайный суффикс: два деплоя в одну секунду не сталкиваются в один relDir.
	return fmt.Sprintf("%s-%04x", now().UTC().Format("20060102-150405"), rand.Intn(0x10000))
}

func (d *Deployer) currentLink() string { return d.root + "/current" }
func (d *Deployer) releasesDir() string { return d.root + "/releases" }
func (d *Deployer) nginxConf() string   { return d.root + "/nginx.conf" }

// ensureRemote — при необходимости поднимает реальное SSH-соединение.
func (d *Deployer) ensureRemote() (func(), error) {
	if d.remote != nil {
		return func() {}, nil
	}
	client, err := dialSSH(d.opts)
	if err != nil {
		return nil, err
	}
	d.remote = &sshRemote{c: client}
	return func() { client.Close() }, nil
}

// Deploy выполняет полный цикл: upload → nginx -t → атомарный switch current →
// DNS A-проверка → certbot. Любая неудача до switch не трогает текущий сайт;
// неудача DNS-проверки откатывает current и удаляет новый релиз (fail-closed).
// Ошибка certbot НЕ откатывает сайт (статика работает по HTTP) — возвращается
// вместе с результатом.
func (d *Deployer) Deploy(ctx context.Context, siteDir string) (DeployResult, error) {
	res := DeployResult{}
	closeSSH, err := d.ensureRemote()
	if err != nil {
		return res, err
	}
	defer closeSSH()

	name := d.releaseName()
	relDir := d.releasesDir() + "/" + name
	res.ReleaseDir = relDir

	// 1. Загрузка файлов релиза (имена — через safeZipName: без ../ и \).
	// Любая ошибка загрузки удаляет частично выложенный релиз (иначе Rollback
	// мог бы переключить трафик на недокачанный каталог).
	files, err := collectSiteFiles(siteDir)
	if err != nil {
		return res, err
	}
	if err := d.remote.MkdirAll(relDir); err != nil {
		return res, fmt.Errorf("deploy: каталог релиза: %w", err)
	}
	for _, f := range files {
		dst := relDir + "/" + f.rel
		if err := d.remote.MkdirAll(path.Dir(dst)); err != nil {
			d.remote.RemoveAll(relDir)
			return res, fmt.Errorf("deploy: каталог %s: %w", path.Dir(dst), err)
		}
		if err := d.remote.PutFile(dst, f.data); err != nil {
			d.remote.RemoveAll(relDir)
			return res, fmt.Errorf("deploy: загрузка %s: %w", f.rel, err)
		}
	}
	if err := d.remote.PutFile(relDir+"/"+releaseCompleteMarker, []byte("ok\n")); err != nil {
		d.remote.RemoveAll(relDir)
		return res, fmt.Errorf("deploy: маркер релиза: %w", err)
	}

	// 2. Конфиг Nginx + nginx -t ДО переключения трафика. Старый конфиг
	// бэкапится и восстанавливается при провале.
	cfg, err := GenerateNginxConfig(NginxOptions{Domain: d.domain, FormdUpstream: d.opts.FormdUpstream})
	if err != nil {
		d.remote.RemoveAll(relDir)
		return res, err
	}
	prevConf := d.nginxConf() + ".prev"
	d.remote.Run("cp -f " + shQuote(d.nginxConf()) + " " + shQuote(prevConf) + " 2>/dev/null || true")
	if err := d.remote.PutFile(d.nginxConf(), []byte(cfg)); err != nil {
		d.remote.RemoveAll(relDir)
		return res, fmt.Errorf("deploy: конфиг nginx: %w", err)
	}
	if err := d.remote.Run("nginx -t"); err != nil {
		d.remote.Run("cp -f " + shQuote(prevConf) + " " + shQuote(d.nginxConf()) + " 2>/dev/null || true")
		d.remote.RemoveAll(relDir)
		return res, fmt.Errorf("deploy: nginx -t не прошёл (релиз %s удалён, текущий сайт не тронут): %w", name, err)
	}

	// 3. Атомарное переключение current. Ошибка Readlink (транспорт) — abort
	// ДО switch: иначе prev="" и откат снёс бы живой симлинк.
	prev, err := d.remote.Readlink(d.currentLink())
	if err != nil {
		d.remote.RemoveAll(relDir)
		return res, fmt.Errorf("deploy: чтение current: %w", err)
	}
	res.PrevTarget = prev
	if err := d.remote.Symlink(relDir, d.currentLink()); err != nil {
		d.remote.RemoveAll(relDir)
		return res, fmt.Errorf("deploy: переключение current: %w", err)
	}

	// 4. DNS A-запись домена — до certbot; провал → откат current и удаление релиза.
	lookup := d.opts.LookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, domain string) ([]net.IP, error) {
			return net.DefaultResolver.LookupIP(ctx, "ip4", domain)
		}
	}
	ips, lErr := lookup(ctx, d.domain)
	if lErr != nil || len(ips) == 0 {
		if rErr := d.rollbackSwitch(prev); rErr != nil {
			// Откат не удался: релиз НЕ удаляем (иначе current повиснет на
			// удалённом каталоге — полный outage вместо отката).
			return res, fmt.Errorf("deploy: DNS-провал %s и ошибка отката current: %w (релиз %s сохранён)", d.domain, rErr, name)
		}
		d.remote.RemoveAll(relDir)
		if lErr != nil {
			return res, fmt.Errorf("deploy: DNS A-запись %s не найдена (откат выполнен): %w", d.domain, lErr)
		}
		return res, fmt.Errorf("deploy: DNS A-запись %s пуста (откат выполнен)", d.domain)
	}

	// 5. certbot --nginx (email валидирован в NewDeployer, кавычки — shQuote).
	cmd := "certbot --nginx -d " + d.domain
	if d.opts.CertbotEmail != "" {
		cmd += " --non-interactive --agree-tos -m " + shQuote(d.opts.CertbotEmail)
	}
	if err := d.remote.Run(cmd); err != nil {
		return res, fmt.Errorf("deploy: certbot не выполнен (сайт опубликован по HTTP): %w", err)
	}
	res.CertbotRan = true
	return res, nil
}

// rollbackSwitch — возврат current на prev ("" → удалить симлинк);
// ошибка возврата пробрасывается наверх (см. Deploy: провал отката).
func (d *Deployer) rollbackSwitch(prev string) error {
	if prev != "" {
		return d.remote.Symlink(prev, d.currentLink())
	}
	return d.remote.RemoveAll(d.currentLink())
}

// Rollback переключает current на самый свежий релиз, ОТЛИЧНЫЙ от текущего.
func (d *Deployer) Rollback() (string, error) {
	closeSSH, err := d.ensureRemote()
	if err != nil {
		return "", err
	}
	defer closeSSH()
	names, err := d.remote.ListDir(d.releasesDir())
	if err != nil {
		return "", fmt.Errorf("deploy: список релизов: %w", err)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	cur, err := d.remote.Readlink(d.currentLink())
	if err != nil {
		return "", fmt.Errorf("deploy: чтение current: %w", err)
	}
	curBase := path.Base(cur)
	for _, n := range names {
		if n == curBase {
			continue
		}
		target := d.releasesDir() + "/" + n
		// Кандидат — только завершённый релиз (маркер): частично закачанные
		// каталоги не переключаются.
		ents, mErr := d.remote.ListDir(target)
		if mErr != nil {
			continue
		}
		hasMarker := false
		for _, e := range ents {
			if e == releaseCompleteMarker {
				hasMarker = true
				break
			}
		}
		if !hasMarker {
			continue
		}
		if err := d.remote.Symlink(target, d.currentLink()); err != nil {
			return "", fmt.Errorf("deploy: откат на %s: %w", n, err)
		}
		return target, nil
	}
	return "", fmt.Errorf("deploy: нет релиза для отката")
}

// siteFile — файл собранного сайта с безопасным rel-именем.
type siteFile struct {
	rel  string
	data []byte
}

// collectSiteFiles — обычные файлы siteDir с безопасными rel-именами.
func collectSiteFiles(siteDir string) ([]siteFile, error) {
	var out []siteFile
	err := filepath.WalkDir(siteDir, func(p string, e fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if e.IsDir() || !e.Type().IsRegular() {
			return nil
		}
		rel, rErr := filepath.Rel(siteDir, p)
		if rErr != nil {
			return rErr
		}
		safe, ok := safeZipName(rel)
		if !ok {
			return fmt.Errorf("deploy: небезопасное имя файла сборки: %q", rel)
		}
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		out = append(out, siteFile{rel: safe, data: data})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("deploy: обход сборки: %w", err)
	}
	return out, nil
}

// shQuote — одинарная кавычка для POSIX-оболочки (все удалённые пути).
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshRemote — Remote поверх реального SSH-соединения (exec-команды).
type sshRemote struct{ c *ssh.Client }

func (r *sshRemote) session(cmd string) (*ssh.Session, error) {
	sess, err := r.c.NewSession()
	if err != nil {
		return nil, err
	}
	return sess, nil
}

func (r *sshRemote) Run(cmd string) error {
	sess, err := r.session(cmd)
	if err != nil {
		return err
	}
	defer sess.Close()
	if err := sess.Run(cmd); err != nil {
		return fmt.Errorf("ssh: %q: %w", cmd, err)
	}
	return nil
}

func (r *sshRemote) PutFile(p string, data []byte) error {
	if err := r.Run("mkdir -p " + shQuote(path.Dir(p))); err != nil {
		return err
	}
	sess, err := r.session("")
	if err != nil {
		return err
	}
	defer sess.Close()
	sess.Stdin = bytes.NewReader(data)
	// Атомарная запись: tmp + mv -T (обрыв соединения не оставляет битый файл).
	tmp := p + ".tmp"
	if err := sess.Run("cat > " + shQuote(tmp) + " && mv -T " + shQuote(tmp) + " " + shQuote(p)); err != nil {
		return fmt.Errorf("ssh: запись %s: %w", p, err)
	}
	return nil
}

func (r *sshRemote) MkdirAll(p string) error {
	return r.Run("mkdir -p " + shQuote(p))
}

func (r *sshRemote) Symlink(target, link string) error {
	// Уникальный tmp: параллельные деплои не затирают друг друга.
	tmp := fmt.Sprintf("%s.tmp-%06x", link, rand.Intn(0xffffff))
	cmd := fmt.Sprintf("ln -s %s %s && mv -T %s %s",
		shQuote(target), shQuote(tmp), shQuote(tmp), shQuote(link))
	return r.Run(cmd)
}

func (r *sshRemote) Readlink(link string) (string, error) {
	sess, err := r.session("")
	if err != nil {
		return "", err
	}
	defer sess.Close()
	q := shQuote(link)
	// Отличать «симлинка нет» (exit 0, пустой вывод) от прочих ошибок транспорта.
	out, err := sess.Output("readlink " + q + " || { [ ! -e " + q + " ] && exit 0 || exit 1; }")
	if err != nil {
		return "", fmt.Errorf("ssh: readlink %s: %w", link, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *sshRemote) RemoveAll(p string) error {
	return r.Run("rm -rf " + shQuote(p))
}

func (r *sshRemote) ListDir(p string) ([]string, error) {
	sess, err := r.session("")
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	out, err := sess.Output("ls -1 " + shQuote(p))
	if err != nil {
		return nil, fmt.Errorf("ssh: ls %s: %w", p, err)
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}

// dialSSH — строгое SSH-соединение: ключ хоста проверяется ТОЛЬКО через
// known_hosts (knownhosts.New). Небезопасный callback игнорирования ключа
// хоста не используется намеренно; отсутствие/недопустимость файла known_hosts — ошибка.
func dialSSH(opts DeployOptions) (*ssh.Client, error) {
	kh := opts.KnownHostsFile
	home, hErr := os.UserHomeDir()
	if kh == "" {
		if hErr != nil {
			return nil, fmt.Errorf("deploy: не найден домашний каталог для known_hosts")
		}
		kh = filepath.Join(home, ".ssh", "known_hosts")
	}
	kb, err := knownhosts.New(kh)
	if err != nil {
		return nil, fmt.Errorf("deploy: строгая проверка ключа хоста (%s): %w", kh, err)
	}
	host := opts.Host
	user, host, ok := strings.Cut(host, "@")
	if !ok || user == "" || host == "" {
		return nil, fmt.Errorf("deploy: Host должен быть вида user@host[:port], получено %q", opts.Host)
	}
	if _, _, pErr := net.SplitHostPort(host); pErr != nil {
		host = net.JoinHostPort(host, "22")
	}
	var signers []ssh.Signer
	if opts.IdentityFile != "" {
		signers = append(signers, loadSigner(opts.IdentityFile)...)
	} else if hErr == nil {
		for _, def := range []string{"id_ed25519", "id_rsa"} {
			signers = append(signers, loadSigner(filepath.Join(home, ".ssh", def))...)
		}
	}
	if len(signers) == 0 {
		return nil, fmt.Errorf("deploy: ключ не найден (IdentityFile или ~/.ssh/id_ed25519/id_rsa)")
	}
	client, err := ssh.Dial("tcp", host, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback: kb,
		Timeout:         10 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("deploy: ssh %s: %w", host, err)
	}
	return client, nil
}

func loadSigner(file string) []ssh.Signer {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil
	}
	return []ssh.Signer{signer}
}
