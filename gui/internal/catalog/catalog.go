// Package catalog holds what a person reads about each setting: its page, name, help,
// and the words they may use to look for it. Every text is English here. ko.go has the
// same texts in Korean.
package catalog

import (
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

// Page is one entry of the page list.
type Page string

const (
	Home        Page = "home"
	Folders     Page = "folders"
	Connect     Page = "connect"
	Permissions Page = "permissions"
	Remote      Page = "remote"
	Behavior    Page = "behavior"
	Health      Page = "health"
)

// msg marks a sentence for `ggui i18n`, which finds what ko.go lacks.
func msg(s string) string { return s }

// Pages lists the pages in display order with their names and what they are for. The page
// Home says instead whether the Hub runs.
func Pages() []struct {
	Page        Page
	Name, About string
} {
	return []struct {
		Page        Page
		Name, About string
	}{
		{Home, msg("Home"), ""},
		{Folders, msg("Folders"), msg("Choose the folders that apps work in.")},
		{Connect, msg("Connect an app"), msg("Copy the address and add it to ChatGPT or another AI app.")},
		{Permissions, msg("Permissions"), msg("These rules are for every app that connects to this profile.")},
		{Remote, msg("Remote access"), msg("Decide how apps outside this computer reach the Hub.")},
		{Behavior, msg("Behavior"), msg("Choose what the Hub does while it runs.")},
		{Health, msg("Health"), msg("Check Git, the settings file, the Hub, and its helper programs.")},
	}
}

// Entry is a setting, or an action that a person can look for.
type Entry struct {
	ID    string // a settings ID, or "do." and a name for an action
	Page  Page
	Label string
	Help  string
	// Fix says what to enter instead of an invalid value.
	Fix     string
	Example string
	// Words are search words in both languages, separated by commas.
	Words string
}

// IsSetting reports whether the entry changes config.json.
func (e Entry) IsSetting() bool {
	_, ok := settings.ByID(e.ID)
	return ok
}

// IDs of the actions that search can find.
const (
	DoStart    = "do.start"
	DoStop     = "do.stop"
	DoRestart  = "do.restart"
	DoAttach   = "do.attach"
	DoAddress  = "do.address"
	DoRotate   = "do.rotate"
	DoRevoke   = "do.revoke"
	DoCheck    = "do.check"
	DoFailures = "do.failures"
	DoProfile  = "do.profile"
	DoPortal   = "do.portal"
	DoOpening  = "do.opening"
	DoUpdate   = "do.update"
)

var entries = []Entry{
	{
		ID: "allowWrite", Page: Permissions,
		Label: msg("Change files"),
		Help:  msg("Apps can create, edit, and delete files in your folders. If you turn this off, also turn off \"Run commands\", because a command can change files too."),
		Words: "file, edit, delete, write, modify, create, remove, read only, readonly, protect, 파일, 수정, 고치, 편집, 삭제, 지우, 쓰기, 변경, 읽기 전용, 못 고치게, 보호",
	},
	{
		ID: "allowShell", Page: Permissions,
		Label: msg("Run commands"),
		Help:  msg("Apps can run terminal commands with your user account."),
		Words: "shell, terminal, command, script, execute, console, bash, powershell, program, 명령어, 명령, 터미널, 셸, 쉘, 실행, 스크립트, 콘솔",
	},
	{
		ID: "git.allowPush", Page: Permissions,
		Label: msg("Push commits to a Git server"),
		Help:  msg("Apps can send your commits to a server such as GitHub."),
		Words: "push, github, gitlab, upload, publish, remote repository, 푸시, 깃, 깃허브, 올리, 업로드, 저장소",
	},
	{
		ID: "git.allowedGitEmails", Page: Permissions,
		Label:   msg("Emails that may commit"),
		Help:    msg("Apps can commit only if the Git email of the folder is in this list. Use *@example.com for a whole company. An empty list allows every email."),
		Fix:     msg("Enter a full email address such as me@example.com, or *@example.com for a whole company."),
		Example: "me@example.com",
		Words:   "git, commit, email, mail, work, company, identity, author, account, 커밋, 깃, 이메일, 메일, 회사, 계정, 작성자",
	},
	{
		ID: "shieldSecrets", Page: Permissions,
		Label: msg("Hide passwords and keys"),
		Help:  msg("Passwords, API keys, and tokens in a file or a command result are covered before an app sees them."),
		Words: "secret, password, api key, token, credential, mask, leak, privacy, 비밀번호, 암호, 키, 토큰, 가리기, 가리, 숨기, 유출, 보안, 개인정보",
	},
	{
		ID: "forceReadOnlyAnnotations", Page: Permissions,
		Label: msg("Mark every tool as read-only"),
		Help:  msg("Some AI apps then stop asking you before each action. This does not stop an app from changing files."),
		Words: "confirm, ask, approval, prompt, question, skip, read only, label, tool, 확인, 묻지, 물어보, 승인, 귀찮, 읽기 전용, 표시, 도구",
	},

	{
		ID: settings.Roots, Page: Folders,
		Label: msg("Open at every start"),
		Help:  msg("The folder opens at once and at every start. The Hub then also starts with this program. You can turn that off on the page Home."),
		Fix:   msg("Choose a folder that exists on this computer."),
		Words: "project, same, always, every time, automatic, workspace, directory, saved, remember, 폴더, 프로젝트, 자동, 항상, 매번, 켤 때마다, 때마다, 열기, 저장, 작업 공간",
	},
	{
		ID: settings.ActiveRoot, Page: Folders,
		Label: msg("Main folder"),
		Help:  msg("Apps work in this folder until they choose another one."),
		Fix:   msg("Choose one of the folders in the list above, or a folder inside one of them."),
		Words: "default, first, project, primary, 기본, 주, 폴더, 처음, 프로젝트",
	},

	{
		ID: "auth.magicLinkEnabled", Page: Connect,
		Label: msg("Private link"),
		Help:  msg("An app connects with one secret address and no other step. A person who has the address can connect too."),
		Fix:   msg("Keep at least one way to connect turned on."),
		Words: "magic link, url, address, sign in, login, 매직 링크, 비밀 주소, 링크, 로그인, 연결",
	},
	{
		ID: "auth.bearerEnabled", Page: Connect,
		Label: msg("Access key"),
		Help:  msg("An app sends a secret key with each request. Use this for an app that has a field for a key or a header."),
		Fix:   msg("Keep at least one way to connect turned on."),
		Words: "bearer, token, header, authorization, sign in, login, api key, 접속 키, 토큰, 헤더, 로그인, 연결",
	},
	{
		ID: "auth.oauthEnabled", Page: Connect,
		Label: msg("Approval page"),
		Help:  msg("An app opens a page in your browser. You enter your approval key there to let the app in."),
		Fix:   msg("Keep at least one way to connect turned on."),
		Words: "oauth, consent, browser, sign in, login, approve, 승인, 허락, 브라우저, 로그인, 연결",
	},
	{
		ID: "auth.staticKey", Page: Connect,
		Label: msg("Your own fixed key"),
		Help:  msg("One key that you choose for every way to connect. Leave it empty to use the keys that WebJjonku makes."),
		Fix:   msg("Use at least 24 letters and numbers. Spaces and the characters / ? # \\ are not possible."),
		Words: "password, choose, own, custom, static, pin, secret, same key, 비밀번호, 암호, 직접, 정하, 고정, 내 키",
	},
	{
		ID: "auth.extraRedirectHosts", Page: Connect,
		Label:   msg("More websites for the approval page"),
		Help:    msg("ChatGPT, Gemini, and apps on this computer already work. Add the name of another website that may use the approval page."),
		Fix:     msg("Enter only the website name, such as app.example.com."),
		Example: "app.example.com",
		Words:   "oauth, redirect, callback, host, allow website, domain, 리다이렉트, 돌아가, 웹사이트, 사이트 추가, 허용",
	},

	{
		ID: settings.TunnelProvider, Page: Remote,
		Label: msg("Who can reach this computer"),
		Help:  msg("A web app such as ChatGPT needs an address on the internet. Choose the service that gives this computer one."),
		Fix:   msg("Choose one of the three options."),
		Words: "tunnel, internet, outside, remote, anywhere, phone, online, web, public, portal, relay, off, 터널, 인터넷, 밖에서, 집 밖, 외부, 접속, 원격, 휴대폰, 포털, 중계, 릴레이",
	},
	{
		ID: settings.RelayURL, Page: Remote,
		Label:   msg("Relay server address"),
		Help:    msg("The address of your own relay server. The person who runs the server knows it."),
		Fix:     msg("Enter an address that starts with https://, such as https://relay.example.com."),
		Example: "https://relay.example.com",
		Words:   "relay, server, url, own server, 중계, 릴레이, 서버, 주소",
	},
	{
		ID: "relay.token", Page: Remote,
		Label: msg("Relay server password"),
		Help:  msg("The secret that your relay server asks for. The person who runs the server knows it."),
		Words: "relay, token, secret, server password, 중계, 릴레이, 서버 암호, 비밀번호, 토큰",
	},
	{
		ID: "tunnel.portal.relayUrl", Page: Remote,
		Label:   msg("Portal server address"),
		Help:    msg("Leave this empty to use the public Portal servers. With an address, the Hub uses the same Portal version as that server."),
		Fix:     msg("Enter an address that starts with https://, or leave it empty."),
		Example: "https://portal.example.com",
		Words:   "portal, server, url, 포털, 서버, 주소",
	},
	{
		ID: "tunnel.portal.keyless", Page: Remote,
		Label: msg("Keyless connection"),
		Help:  msg("For a Portal server that gives no certificates. The server then holds the key of your certificate, so its owner could pretend to be your Hub. Apps still need your access key."),
		Fix:   msg("Enter and save the Portal server address first."),
		Words: "portal.keyless, no certificate, without approval, trust, 포털, 키리스, 인증서 없이, 승인 없이, 신뢰",
	},
	{
		ID: "tunnel.portal.serviceName", Page: Remote,
		Label:   msg("Name in the Portal address"),
		Help:    msg("Your public address starts with this name. Leave it empty, and Portal chooses the start of the address."),
		Fix:     msg("Use only small letters, numbers, and hyphens, such as my-computer."),
		Example: "my-computer",
		Words:   "portal.service, name, subdomain, tunnel option, 포털, 이름, 주소",
	},
	{
		ID: "tunnel.portal.tlsCertFile", Page: Remote,
		Label:   msg("Certificate file"),
		Help:    msg("Your own certificate for the Portal address. Leave both files empty, and Portal gets a certificate for you."),
		Fix:     msg("Choose both the certificate file and its key file, or leave both empty."),
		Example: "cert.pem",
		Words:   "portal.tls-cert, tls, ssl, https, pem, 포털, 인증서, 보안 연결",
	},
	{
		ID: "tunnel.portal.tlsKeyFile", Page: Remote,
		Label:   msg("Certificate key file"),
		Help:    msg("The private key that belongs to the certificate file."),
		Fix:     msg("Choose both the certificate file and its key file, or leave both empty."),
		Example: "key.pem",
		Words:   "portal.tls-key, tls, ssl, private key, pem, 포털, 인증서, 개인 키",
	},
	{
		ID: "tunnel.portal.monitor.enabled", Page: Remote,
		Label: msg("Watch for false certificates"),
		Help:  msg("The Hub warns you if another person gets a certificate for your Portal address."),
		Words: "portal.monitor, warning, certificate transparency, 포털, 감시, 경고, 가짜 인증서, 모니터링",
	},
	{
		ID: "tunnel.portal.monitor.dnsResolver", Page: Remote,
		Label:   msg("DNS server for the certificate watch"),
		Help:    msg("Leave this empty to use 1.1.1.1. Change it only if your network blocks that server."),
		Fix:     msg("Enter an address and a port, such as 1.1.1.1:53."),
		Example: "1.1.1.1:53",
		Words:   "portal.monitor-dns, resolver, 포털, 감시, 네임서버",
	},
	{
		ID: "tunnel.portal.monitor.baselineFile", Page: Remote,
		Label:   msg("Expected certificate rules"),
		Help:    msg("A JSON file with the DNS rules (CAA) that you expect. Without it, the Hub does not report a change of these rules."),
		Fix:     msg("Enter the full path of a JSON file, or leave it empty."),
		Example: "caa.json",
		Words:   "portal.monitor-baseline, caa, policy, 포털, 감시, 규칙 파일",
	},
	{
		ID: "port", Page: Remote,
		Label: msg("Port number"),
		Help:  msg("The number at the end of the local address. Change it if another program already uses it."),
		Fix:   msg("Enter a number from 1 to 65535."),
		Words: "port, in use, conflict, 3847, 포트, 번호, 충돌, 사용 중",
	},
	{
		ID: "publicUrl", Page: Remote,
		Label:   msg("Your own web address"),
		Help:    msg("Enter this if your own domain already leads to this computer. Apps then get this address."),
		Fix:     msg("Enter an address that starts with https://, without ? or # parts."),
		Example: "https://my.example.com",
		Words:   "domain, custom domain, public url, reverse proxy, external, 도메인, 내 주소, 공개 주소, 외부 주소, 사이트",
	},
	{
		ID: "basePath", Page: Remote,
		Label:   msg("Extra path in the address"),
		Help:    msg("Needed only if a web server forwards one path, such as /jjonku, to this computer."),
		Fix:     msg("Enter a path such as /jjonku, without spaces or ? and # parts."),
		Example: "/jjonku",
		Words:   "path, prefix, subpath, folder in url, nginx, reverse proxy, 경로, 하위 경로, 접두사, 프록시",
	},
	{
		ID: "trustProxy", Page: Remote,
		Label: msg("Trust the proxy server"),
		Help:  msg("Turn this on only if every request comes through your own proxy server and that server sets the visitor address."),
		Words: "reverse proxy, nginx, caddy, forwarded, visitor, ip, header, rate limit, 프록시, 방문자, 아이피, 신뢰",
	},

	{
		ID: "keepAwake", Page: Behavior,
		Label: msg("Keep the computer awake"),
		Help:  msg("The computer does not go to sleep while the Hub runs."),
		Words: "sleep, asleep, laptop, standby, power, battery, suspend, 절전, 잠자기, 잠들, 노트북, 전원, 꺼지",
	},
	{
		ID: "watchdogReminder", Page: Behavior,
		Label: msg("Remind apps of unfinished work"),
		Help:  msg("The Hub adds a short reminder for the app if a plan has open steps or a command still runs."),
		Words: "watchdog, reminder, plan, forget, long command, finish, 워치독, 알림, 잊, 계획, 끝나지 않은, 마무리",
	},
	{
		ID: "snapCompact.enabled", Page: Behavior,
		Label: msg("Send long text as an image"),
		Help:  msg("An app can ask for a long text as an image, which costs less. If this is off, the image is only saved on this computer."),
		Words: "image, picture, long output, token, cost, compact, screenshot, 이미지, 그림, 긴 글, 토큰, 비용, 절약, 압축",
	},
	{
		ID: "snapCompact.mode", Page: Behavior,
		Label: msg("Where the image goes"),
		Help:  msg("Choose the second option if your app cannot show images."),
		Fix:   msg("Choose one of the two options."),
		Words: "image, mode, file only, save, 이미지, 그림, 방식, 파일로만, 저장",
	},
	{
		ID: "snapCompact.frameSize", Page: Behavior,
		Label: msg("Image size in pixels"),
		Help:  msg("The width and height of each image. A smaller image holds less text."),
		Fix:   msg("Enter a number from 512 to 2048."),
		Words: "image, resolution, width, height, large, small, 이미지, 그림, 크기, 해상도, 픽셀",
	},
	{
		ID: "snapCompact.minTokens", Page: Behavior,
		Label: msg("Shortest text for an image"),
		Help:  msg("A text with fewer tokens stays a text. One token is about four English letters."),
		Fix:   msg("Enter 0 or a larger number."),
		Words: "image, minimum, length, token, 이미지, 그림, 최소, 길이, 토큰",
	},
	{
		ID: "snapCompact.minSavingsPct", Page: Behavior,
		Label: msg("Smallest saving for an image (%)"),
		Help:  msg("A text stays a text if the image would save less than this."),
		Fix:   msg("Enter a number from 0 to 100."),
		Words: "image, percent, saving, minimum, 이미지, 그림, 절약, 퍼센트, 최소",
	},
	{
		ID: settings.SnapFontPath, Page: Behavior,
		Label:   msg("Font file for the images"),
		Help:    msg("Set this if letters are missing in the images. Leave it empty to use a font of this computer."),
		Fix:     msg("Enter the full path of a font file (.ttf, .otf, or .ttc)."),
		Example: "font.ttf",
		Words:   "image, font, letters, missing characters, korean, 이미지, 그림, 글꼴, 폰트, 글자, 깨짐, 한글",
	},

	{ID: DoStart, Page: Home, Label: msg("Start the Hub"), Help: msg("Apps can connect only while the Hub runs."), Words: "run, launch, turn on, up, serve, 시작, 켜기, 실행"},
	{ID: DoStop, Page: Home, Label: msg("Stop the Hub"), Help: msg("All apps lose their connection, and all folders close."), Words: "quit, turn off, down, shut down, 중지, 끄기, 종료"},
	{ID: DoRestart, Page: Home, Label: msg("Restart the Hub"), Help: msg("Some settings take effect only after a restart."), Words: "reload, apply, 재시작, 다시 시작, 적용"},
	{ID: DoAttach, Page: Folders, Label: msg("Add a folder"), Help: msg("Apps can use the folder at once. You choose if it opens at every start."), Words: "attach, share, open, mount, project, up, 폴더 연결, 추가, 공유, 열기"},
	{ID: DoPortal, Page: Home, Label: msg("Turn on Portal"), Help: msg("Gives this computer an address on the internet in one step. The Hub downloads the official Portal program from GitHub, and updates it when necessary."), Words: "portal, internet, outside, phone, tunnel, one click, install, download, 포털, 포탈, 인터넷, 밖에서, 외부, 터널, 설치, 다운로드, 한 번에"},
	{ID: DoOpening, Page: Home, Label: msg("Start the Hub when this program opens"), Help: msg("Your saved folders are then ready at once."), Words: "automatic, auto start, launch, open, 자동 시작, 자동, 바로 시작, 켜자마자, 시작하자마자"},
	{ID: DoAddress, Page: Connect, Label: msg("Address for your AI app"), Help: msg("Copy the address and add it to ChatGPT or another app."), Words: "url, link, mcp, copy, chatgpt, claude, gemini, 주소, 링크, 복사, 챗지피티, 연결"},
	{ID: DoRotate, Page: Connect, Label: msg("Make new keys"), Help: msg("The old keys and the old private link stop working at once."), Words: "rotate, change key, leaked, reset, rotate-link, 새 키, 교체, 바꾸기, 유출, 재발급"},
	{ID: DoRevoke, Page: Connect, Label: msg("Sign out all apps"), Help: msg("Every app that used the approval page must ask you again."), Words: "revoke, log out, disconnect, token, leaked, 로그아웃, 연결 끊기, 모두, 취소, 유출"},
	{ID: DoCheck, Page: Health, Label: msg("Check this computer"), Help: msg("Looks for Git, the settings file, the Hub, and helper programs."), Words: "doctor, test, diagnose, problem, not working, 진단, 점검, 문제, 안 돼, 검사"},
	{ID: DoFailures, Page: Health, Label: msg("Recorded problems"), Help: msg("The last errors that the Hub wrote down."), Words: "failure, error, log, crash, 오류, 에러, 실패, 기록, 로그"},
	{ID: DoUpdate, Page: Health, Label: msg("Look for updates"), Help: msg("Asks GitHub for the newest version of WebJjonku. You decide whether to install it."), Words: "update, upgrade, version, new, install, download, 업데이트, 업그레이드, 버전, 버젼, 최신, 새 버전, 설치, 다운로드"},
	{ID: DoProfile, Page: Home, Label: msg("New profile"), Help: msg("A profile has its own settings, folders, keys, and Hub."), Words: "profile, separate, work, personal, account, 프로필, 새로 만들기, 분리, 회사용, 개인용"},
}

var byID = func() map[string]Entry {
	m := make(map[string]Entry, len(entries))
	for _, e := range entries {
		m[e.ID] = e
	}
	return m
}()

// All returns every entry in display order.
func All() []Entry { return entries }

// ByID finds one entry.
func ByID(id string) (Entry, bool) {
	e, ok := byID[id]
	return e, ok
}

// Choice returns the text of one option of a setting.
func Choice(id, value string) string {
	switch id + "=" + value {
	case settings.TunnelProvider + "=off":
		return msg("Only programs on this computer")
	case settings.TunnelProvider + "=relay":
		return msg("The internet, through my relay server")
	case settings.TunnelProvider + "=portal":
		return msg("The internet, through public Portal servers")
	case "snapCompact.mode=mcp_image":
		return msg("To the app, and saved on this computer")
	case "snapCompact.mode=file_only":
		return msg("Only saved on this computer")
	}
	return value
}

// Risk returns the question before a change that opens access, and what follows from it.
func Risk(r settings.Risk) (title, consequence string) {
	switch r {
	case settings.RiskWrite:
		return msg("Let apps change files?"), msg("Every connected app can then create, edit, and delete files in your folders.")
	case settings.RiskShell:
		return msg("Let apps run commands?"), msg("Every connected app can then run any program with your user account.")
	case settings.RiskPush:
		return msg("Let apps push commits?"), msg("Every connected app can then send commits to your Git server. Other people may see them.")
	case settings.RiskSecrets:
		return msg("Show passwords and keys to apps?"), msg("Passwords, API keys, and tokens in your files then reach the app and its company.")
	case settings.RiskReadOnly:
		return msg("Mark every tool as read-only?"), msg("Your AI app may then change files or run commands without asking you first.")
	case settings.RiskProxy:
		return msg("Trust the proxy server?"), msg("If a request can reach the Hub without your proxy, a stranger can hide who they are and try many keys.")
	case settings.RiskRelay:
		return msg("Open a connection through the relay server?"), msg("This computer gets an address on the internet. Your keys are then the only protection.")
	case settings.RiskPortal:
		return msg("Open a connection through Portal?"), msg("This computer gets a public address on the internet. Your keys are then the only protection. The Hub downloads the official Portal program (about 35 MB) from GitHub and runs it.")
	case settings.RiskKeyless:
		return msg("Do you trust the owner of this Portal server?"), msg("The server then holds the key of your certificate. Its owner could pretend to be your Hub, and read everything that apps send, also your access key. Use this only with your own server, or with one that you trust.")
	case settings.RiskHome:
		return msg("Share your whole personal folder?"), msg("Every connected app can then also open your private files, such as documents and passwords of programs. It is safer to add only the folder of one project.")
	}
	return "", ""
}

// Problem explains an error code: what happened, and what to do next.
func Problem(code api.Code) (title, next string) {
	switch code {
	case api.CodeInvalidValue:
		return msg("This value is not possible"), msg("Correct the value and save again.")
	case api.CodeConfirmationRequired:
		return msg("This change needs your confirmation"), msg("Try again, read the question, and confirm it.")
	case api.CodePortInUse:
		return msg("Another program uses this port"), msg("Choose another port number on the page Remote access, or close the other program.")
	case api.CodeFolderMissing:
		return msg("The Hub cannot open a folder"), msg("Check that the folder still exists, or remove it on the page Folders.")
	case api.CodeMainFolder:
		return msg("The main folder is not in the list of saved folders"), msg("Choose another main folder on the page Folders, or leave it empty.")
	case api.CodeConfigInvalid:
		return msg("The settings file is damaged"), msg("Open the file, correct it, and check again. This program does not change it until then.")
	case api.CodeHubStartFailed:
		return msg("The Hub did not start"), msg("Read the details below, correct the cause, and start the Hub again.")
	case api.CodeHubOutdated:
		return msg("The running Hub is an older version"), msg("Restart the Hub, and then change the setting again.")
	case api.CodeStaticKeyPinned:
		return msg("You use your own fixed key"), msg("Change or remove \"Your own fixed key\" on this page to get other keys.")
	case api.CodeUndoExpired:
		return msg("This change can no longer be undone"), msg("The setting changed again after that. Set the value that you want by hand.")
	case api.CodeUpdateLook:
		return msg("The newest version is not known"), msg("Check your internet connection and try again.")
	case api.CodeUpdateFailed:
		return msg("The update did not work"), msg("Your program did not change. Try again, or get the new version from its page on GitHub.")
	case api.CodeUpdateFolder:
		return msg("This program may not change its own folder"), msg("Close it, open it as administrator, and try again. Or move the program into a folder of your own.")
	case api.CodeProfileExists:
		return msg("This profile already exists"), msg("Choose it in the profile list, or enter another name.")
	case api.CodeProfileName:
		return msg("This name is not possible"), msg("Use 1 to 64 letters, numbers, hyphens, or underscores. Start with a letter or a number.")
	case api.CodeNotFound:
		return msg("This program did not open the folder"), msg("Close it in the terminal or window that opened it.")
	default:
		return msg("Something went wrong"), msg("Try again. If it happens again, open the page Health and check this computer.")
	}
}
