package main

// Mode "mesh temporaire" (--ssh) : donne au technicien un accès SSH éphémère
// au PC à dépanner, SUR PLACE (même réseau local / hotspot), avec la même
// ergonomie que le mesh SSH de la flotte (ssh, scp) mais :
//   - une clé publique DÉDIÉE au dépannage (jamais la clé de la flotte),
//   - un consentement explicite tapé par la personne devant le PC,
//   - un pare-feu limité au sous-réseau local,
//   - un retour à l'état initial automatique (fin de session, expiration,
//     ou --cleanup après un plantage). Tout ce qui est modifié est consigné
//     dans un fichier d'état AVANT la modification.

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

const (
	sshMarker       = "depanpc-temp"
	sshFirewallRule = "depanpc-ssh-temp"
	sshExpireTask   = "depanpc-ssh-expire"
	sshStateDir     = `C:\ProgramData\depanpc`
	sshStateFile    = `C:\ProgramData\depanpc\ssh_state.json`
	sshAdminKeys    = `C:\ProgramData\ssh\administrators_authorized_keys`
	sshHostPubKey   = `C:\ProgramData\ssh\ssh_host_ed25519_key.pub`
	sshDefaultTTL   = 4 * time.Hour
)

// depanSSHPubKey est la clé publique du technicien, injectée au build
// (-ldflags "-X main.depanSSHPubKey=ssh-ed25519 AAAA...") ou passée par --pubkey.
var depanSSHPubKey = ""

type sshState struct {
	Version         string    `json:"version"`
	StartedAt       time.Time `json:"started_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	CapabilityByUs  bool      `json:"capability_installed_by_us"`
	SshdExisted     bool      `json:"sshd_existed"`
	SshdWasRunning  bool      `json:"sshd_was_running"`
	SshdStartType   string    `json:"sshd_start_type"`
	KeysFileExisted bool      `json:"keys_file_existed"`
	FirewallAdded   bool      `json:"firewall_rule_added"`
	ExpireTaskAdded bool      `json:"expire_task_added"`
	KeyLineAdded    string    `json:"key_line_added"`
}

var keyRe = regexp.MustCompile(`^ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA[A-Za-z0-9+/]{44}$`)

// validatePubKey n'accepte qu'une clé ed25519 sur UNE ligne, sans options ni
// commentaire : la ligne finale est reconstruite par buildKeyLine, jamais
// copiée telle quelle (évite d'injecter des options dans authorized_keys).
func validatePubKey(s string) (string, error) {
	s = strings.TrimSpace(s)
	f := strings.Fields(s)
	if len(f) < 2 || strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("clé publique invalide (format attendu : ssh-ed25519 AAAA...)")
	}
	k := f[0] + " " + f[1]
	if !keyRe.MatchString(k) {
		return "", fmt.Errorf("clé publique invalide (ed25519 uniquement)")
	}
	return k, nil
}

func buildKeyLine(pub string, expires time.Time) string {
	return fmt.Sprintf("restrict,pty %s %s expires=%s", pub, sshMarker, expires.UTC().Format("20060102T150405Z"))
}

func isOurLine(line string) bool {
	f := strings.Fields(line)
	for _, w := range f {
		if w == sshMarker {
			return true
		}
	}
	return false
}

// removeKeyLines retire toutes les lignes marquées depanpc-temp et laisse le
// reste du fichier strictement intact.
func removeKeyLines(content string) (string, int) {
	var out []string
	n := 0
	for _, l := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		if isOurLine(l) {
			n++
			continue
		}
		out = append(out, l)
	}
	res := strings.Join(out, "\n")
	return strings.ReplaceAll(res, "\n", "\r\n"), n
}

// addKeyLine est idempotent : une seule ligne marquée en fin de fichier.
func addKeyLine(content, line string) string {
	base, _ := removeKeyLines(content)
	base = strings.TrimRight(base, "\r\n")
	if base != "" {
		base += "\r\n"
	}
	return base + line + "\r\n"
}

func psEncode(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 0, len(u)*2)
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// ps exécute un script PowerShell et renvoie UNIQUEMENT sa sortie standard
// (jamais stderr : le bruit CLIXML/progression faussait les comparaisons, ce
// qui avait fait croire à un sshd arrêté lors du premier essai réel).
func ps(script string) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-OutputFormat", "Text", "-EncodedCommand", psEncode("$ProgressPreference='SilentlyContinue';"+script)).Output()
	return strings.TrimSpace(decodeOEM(out)), err
}

func isAdmin() bool { return exec.Command("net", "session").Run() == nil }

func relaunchElevated(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	var al []string
	for _, a := range args {
		al = append(al, q(a))
	}
	script := fmt.Sprintf("Start-Process -FilePath %s -ArgumentList %s -Verb RunAs", q(exe), strings.Join(al, ","))
	if len(al) == 0 {
		script = fmt.Sprintf("Start-Process -FilePath %s -Verb RunAs", q(exe))
	}
	_, err = ps(script)
	return err
}

func saveState(s *sshState) error {
	if err := os.MkdirAll(sshStateDir, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(sshStateFile, b, 0o600)
}

func loadState() (*sshState, error) {
	b, err := os.ReadFile(sshStateFile)
	if err != nil {
		return nil, err
	}
	var s sshState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func runSSHMode(args []string) int {
	var pubKey, ttlStr string
	var cleanup, dry bool
	ttl := sshDefaultTTL
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--cleanup", "-cleanup":
			cleanup = true
		case "--dry-run":
			dry = true
		case "--pubkey":
			if i+1 < len(args) {
				pubKey = args[i+1]
				i++
			}
		case "--ssh-ttl":
			if i+1 < len(args) {
				ttlStr = args[i+1]
				i++
			}
		}
	}
	if ttlStr != "" {
		d, err := time.ParseDuration(ttlStr)
		if err != nil || d < 5*time.Minute || d > 24*time.Hour {
			fmt.Println("Durée invalide (entre 5m et 24h, ex: 2h).")
			return 2
		}
		ttl = d
	}

	if !dry && !isAdmin() {
		fmt.Println("Droits administrateur requis : une fenêtre Windows va demander l'autorisation (oui).")
		if err := relaunchElevated(args); err != nil {
			fmt.Println("Impossible de relancer en administrateur :", err)
			return 1
		}
		return 0
	}

	if cleanup {
		return doCleanup()
	}

	if pubKey == "" {
		pubKey = depanSSHPubKey
	}
	pub, err := validatePubKey(pubKey)
	if err != nil {
		fmt.Println("Erreur :", err)
		return 2
	}

	if _, err := os.Stat(sshStateFile); err == nil {
		fmt.Println("Une session précédente n'a pas été nettoyée : remise en état d'abord...")
		if rc := doCleanup(); rc != 0 {
			return rc
		}
	}

	host, _ := os.Hostname()
	fmt.Println("=== DEPAN PC — accès SSH temporaire ===")
	fmt.Println("Ce programme va, sur CE PC, pour la durée du dépannage :")
	fmt.Println("  1. activer le serveur SSH de Windows (OpenSSH), l'installer s'il est absent ;")
	fmt.Println("  2. autoriser UNE clé du technicien (restreinte : pas de redirection de ports) ;")
	fmt.Println("  3. ouvrir le port 22 UNIQUEMENT au réseau local (pare-feu) ;")
	fmt.Printf("  4. tout remettre comme avant à la fin, ou automatiquement dans %s.\n", ttl)
	fmt.Println("Le technicien aura alors un accès complet à ce PC (fichiers, programmes, réglages).")
	if dry {
		fmt.Println("[--dry-run] aucune modification ne sera faite. Clé :", pub[:30]+"...")
		return 0
	}
	fmt.Print("Tapez OUI (en majuscules) pour accepter, autre chose pour annuler : ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(line) != "OUI" {
		fmt.Println("Annulé. Rien n'a été modifié.")
		return 0
	}

	st := &sshState{Version: buildVersion, StartedAt: time.Now(), ExpiresAt: time.Now().Add(ttl)}
	logf := func(m string) { fmt.Println(" -", m) }

	// Etat initial de sshd
	out, _ := ps(`$s=Get-Service sshd -ErrorAction SilentlyContinue; if($s){"$($s.Status)|$($s.StartType)"}`)
	if out != "" {
		p := strings.Split(out, "|")
		st.SshdExisted = true
		st.SshdWasRunning = strings.Contains(p[0], "Running")
		if len(p) > 1 {
			st.SshdStartType = p[1]
		}
	}
	if err := saveState(st); err != nil {
		fmt.Println("Impossible d'écrire l'état :", err)
		return 1
	}

	if !st.SshdExisted {
		logf("installation d'OpenSSH Server (peut prendre quelques minutes, internet requis)...")
		_, _ = ps(`$n=(Get-WindowsCapability -Online -Name 'OpenSSH.Server*' | Select -First 1).Name; Add-WindowsCapability -Online -Name $n | Out-Null`)
		o, _ := ps(`if(Get-Service sshd -ErrorAction SilentlyContinue){'ok'}`)
		if o != "ok" {
			fmt.Println("Echec de l'installation d'OpenSSH Server. Aucune autre modification faite.")
			doCleanup()
			return 1
		}
		st.CapabilityByUs = true
		saveState(st)
	}

	// Clé autorisée
	var existing string
	if b, err := os.ReadFile(sshAdminKeys); err == nil {
		existing = string(b)
		st.KeysFileExisted = true
	}
	line2 := buildKeyLine(pub, st.ExpiresAt)
	st.KeyLineAdded = line2
	saveState(st)
	_ = os.MkdirAll(`C:\ProgramData\ssh`, 0o755)
	if err := os.WriteFile(sshAdminKeys, []byte(addKeyLine(existing, line2)), 0o600); err != nil {
		fmt.Println("Impossible d'écrire la clé autorisée :", err)
		doCleanup()
		return 1
	}
	if !st.KeysFileExisted {
		_, _ = ps(`icacls 'C:\ProgramData\ssh\administrators_authorized_keys' /inheritance:r /grant '*S-1-5-32-544:F' '*S-1-5-18:F' | Out-Null`)
	}
	logf("clé du technicien autorisée")

	// Pare-feu limité au sous-réseau local
	st.FirewallAdded = true
	saveState(st)
	_, _ = ps(fmt.Sprintf(`Remove-NetFirewallRule -Name '%s' -ErrorAction SilentlyContinue; New-NetFirewallRule -Name '%s' -DisplayName 'DepanPC SSH temporaire' -Direction Inbound -Protocol TCP -LocalPort 22 -Action Allow -RemoteAddress LocalSubnet -Profile Any | Out-Null`, sshFirewallRule, sshFirewallRule))
	logf("port 22 ouvert au réseau local uniquement")

	// Expiration automatique indépendante de l'exe (tâche système)
	exp := st.ExpiresAt.Local()
	expScript := fmt.Sprintf(`$f='%s'; if(Test-Path $f){$l=Get-Content $f | ? {$_ -notmatch '%s'}; Set-Content $f $l}; Remove-NetFirewallRule -Name '%s' -ErrorAction SilentlyContinue; Unregister-ScheduledTask -TaskName '%s' -Confirm:$false -ErrorAction SilentlyContinue`, sshAdminKeys, sshMarker, sshFirewallRule, sshExpireTask)
	taskCmd := fmt.Sprintf(`powershell -NoProfile -EncodedCommand %s`, psEncode(expScript))
	if len(taskCmd) < 8000 {
		o, err := ps(fmt.Sprintf(`$a=New-ScheduledTaskAction -Execute 'powershell.exe' -Argument '-NoProfile -EncodedCommand %s'; $t=New-ScheduledTaskTrigger -Once -At ([datetime]'%s'); $p=New-ScheduledTaskPrincipal -UserId 'SYSTEM' -RunLevel Highest; $s=New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable; Register-ScheduledTask -TaskName '%s' -Action $a -Trigger $t -Principal $p -Settings $s -Force | Out-Null`, psEncode(expScript), exp.Format("2006-01-02T15:04:05"), sshExpireTask))
		_ = o
		if err == nil {
			st.ExpireTaskAdded = true
			saveState(st)
			logf("expiration automatique programmée à " + exp.Format("15:04"))
		}
	}

	// Démarrage de sshd
	// On ne touche au service que s'il est arrêté (et au type de démarrage
	// seulement s'il est désactivé) : un sshd déjà actif reste strictement
	// inchangé pendant la session.
	if !st.SshdWasRunning {
		_, _ = ps(`$s=Get-Service sshd; if($s.StartType -eq 'Disabled'){Set-Service sshd -StartupType Manual}; Start-Service sshd`)
	}
	if o, _ := ps(`(Get-Service sshd).Status`); !strings.Contains(o, "Running") {
		fmt.Println("sshd ne démarre pas. Remise en état.")
		doCleanup()
		return 1
	}
	logf("serveur SSH démarré")

	fp, _ := ps(fmt.Sprintf(`if(Test-Path '%s'){ssh-keygen -l -f '%s'}`, sshHostPubKey, sshHostPubKey))
	user := os.Getenv("USERNAME")
	fmt.Println()
	fmt.Println("=== PRÊT — donnez ceci au technicien ===")
	fmt.Printf("PC            : %s\n", host)
	fmt.Printf("Adresses IP   : %s\n", strings.Join(localIPv4Addrs(), ", "))
	fmt.Printf("Empreinte SSH : %s\n", fp)
	fmt.Printf("Compte        : un compte administrateur de ce PC (session actuelle : %s)\n", user)
	fmt.Printf("Expire à      : %s\n", exp.Format("15:04"))
	fmt.Println("Laissez cette fenêtre ouverte. Appuyez sur ENTRÉE pour terminer et tout remettre comme avant.")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() { bufio.NewReader(os.Stdin).ReadString('\n'); close(done) }()
	select {
	case <-done:
	case <-sig:
	case <-time.After(ttl):
		fmt.Println("Durée écoulée.")
	}
	fmt.Println("Fin de session : remise en état...")
	return doCleanup()
}

// doCleanup remet le PC dans son état initial d'après le fichier d'état. Il
// est idempotent et sûr à relancer : chaque étape ne touche que ce que le
// programme a lui-même ajouté.
func doCleanup() int {
	st, err := loadState()
	if err != nil {
		fmt.Println("Rien à nettoyer (aucune session SSH temporaire enregistrée).")
		// filet de sécurité : retirer d'éventuelles lignes marquées orphelines
		removeOrphanLines()
		return 0
	}
	rc := 0
	removeOrphanLines()
	fmt.Println(" - clé du technicien retirée")
	if st.FirewallAdded {
		ps(fmt.Sprintf(`Remove-NetFirewallRule -Name '%s' -ErrorAction SilentlyContinue`, sshFirewallRule))
		fmt.Println(" - règle de pare-feu supprimée")
	}
	if st.ExpireTaskAdded {
		ps(fmt.Sprintf(`Unregister-ScheduledTask -TaskName '%s' -Confirm:$false -ErrorAction SilentlyContinue`, sshExpireTask))
	}
	if st.CapabilityByUs {
		ps(`Stop-Service sshd -Force -ErrorAction SilentlyContinue; $n=(Get-WindowsCapability -Online -Name 'OpenSSH.Server*' | Select -First 1).Name; Remove-WindowsCapability -Online -Name $n | Out-Null`)
		fmt.Println(" - OpenSSH Server désinstallé (il n'était pas là avant)")
	} else if st.SshdExisted {
		if !st.SshdWasRunning {
			ps(`Stop-Service sshd -Force -ErrorAction SilentlyContinue`)
			if st.SshdStartType != "" {
				ps(fmt.Sprintf(`Set-Service sshd -StartupType %s`, sanitizeStartType(st.SshdStartType)))
			}
		}
		fmt.Println(" - service SSH remis dans son état d'origine")
	}
	if !st.KeysFileExisted {
		if b, err := os.ReadFile(sshAdminKeys); err == nil && strings.TrimSpace(string(b)) == "" {
			os.Remove(sshAdminKeys)
		}
	}
	os.Remove(sshStateFile)
	fmt.Println("PC remis comme avant.")
	return rc
}

func sanitizeStartType(s string) string {
	switch s {
	case "Automatic", "Manual", "Disabled":
		return s
	}
	return "Manual"
}

func removeOrphanLines() {
	b, err := os.ReadFile(sshAdminKeys)
	if err != nil {
		return
	}
	res, n := removeKeyLines(string(b))
	if n > 0 {
		os.WriteFile(sshAdminKeys, []byte(res), 0o600)
	}
}

var _ = net.IPv4len
