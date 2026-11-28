# CLI 및 릴레이 레퍼런스

이 문서는 v2 CLI 서브커맨드, `config.json` 기본값, 환경 변수, 그리고 `Dockerfile.relay`를 사용한 릴레이 서버 배포 방법을 안내합니다.

---

## CLI 서브커맨드

### 전역 플래그

| 플래그 | 설명 |
|--------|------|
| `--config-dir <dir>` | 사용자 지정 기본 설정 디렉터리 |
| `--profile <name>` | 프로필 이름 (`WEBJJONKU_PROFILE` 및 `.webjjonku-profile`보다 우선) |
| `--json` | JSON 형식으로 결과 출력 |
| `--version` | 바이너리 버전 및 커밋 출력 |

### 주요 명령어

| 명령어 | 설명 |
|--------|------|
| `webjjonku up [dir]` | 지정한 디렉터리(기본값: 현재 디렉터리)와 현재 쉘 환경을 프로필 Hub에 어태치(Hub 미실행 시 자동 기동) |
| `webjjonku serve` | 포그라운드 상주형 프로필 Hub 실행 (`--root`로 초기 디렉터리 지정 가능) |
| `webjjonku status` | 실행 중인 Hub 상태, 마운트 목록, Magic Link / MCP URL 출력 (오프라인 시 저장된 URL 표시) |
| `webjjonku down` | 해당 프로필의 실행 중인 Hub를 정상 종료 |
| `webjjonku rotate-link` | 영구 저장된 Magic Link(`wjm_`), Bearer(`wjb_`), OAuth 승인 키(`wjk_`) 교체 (`staticKey` 고정 시 오류 반환) |
| `webjjonku revoke` | 발급된 모든 OAuth 2.1 액세스/리프레시 토큰 폐기 (실행 중 IPC 또는 오프라인) |
| `webjjonku config <subcmd>` | 프로필 설정 조회 및 변경 (실행 중 IPC 실시간 반영 또는 오프라인 원자적 저장) |
| `webjjonku doctor` | 런타임 의존성, 설정 유효성, 프로필 감지, Hub 실행 상태 진단 (`healthy` / `degraded`) |
| `webjjonku relay` | 다중 프로필 지원 초경량 WebSocket+Yamux 릴레이 서버 실행 |

### Hub 시작 플래그 (`up`, `serve`)

- `--name <alias>` (`up` 전용): 디렉터리 짧은 별칭 (기본값: 폴더 이름).
- `--foreground` (`up` 전용): 백그라운드 데몬을 띄우지 않고 현재 프로세스에서 Hub 직접 실행.
- `--port <int>`: 로컬 MCP HTTP 포트 (기본값 `3847`).
- `--base-path <path>`: 리버스 프록시 하위 경로 접두사 (예: `/jjonku`).
- `--public-url <url>`: 외부 HTTPS 기본 URL (예: `https://my.domain/jjonku/work`).
- `--key <secret>`: 고정 Magic Link / Bearer 키 지정 (`24`바이트 이상, 또는 `WEBJJONKU_KEY`).
- `--relay <url>`: 아웃바운드 릴레이 서버 URL (예: `https://relay.example.com/jjonku`).
- `--relay-token <token>`: 릴레이 공유 인증 토큰 (또는 `WEBJJONKU_RELAY_TOKEN`).
- `--trust-proxy`: 레이트 리밋 시 `X-Forwarded-For` / `X-Real-IP` 헤더 신뢰.
- `--read-only`, `--no-shell`, `--no-push`, `--no-secret-shield`: 권한 제한 플래그.
- `--keep-hub`: 모든 어태치 터미널이 종료되어도 프로필 Hub 유지.

### `webjjonku config` 서브커맨드

- `config show` (별칭 `get`)
- `config set-base-path <path>`
- `config set-public-url <url>`
- `config set-key <secret>` (`""` 전달 시 고정 키 해제)
- `config allowed-emails <email1,email2,...>` (`""` 전달 시 해제; 정확 이메일 및 `*@domain` 지원)
- `config relay <url> [token]` (`""` 전달 시 릴레이 설정 해제)
- `config snap-mode <mcp_image|file_only>`
- 불리언 설정: `read-only`, `shell`, `git-push`, `secret-shield`, `keep-awake`, `force-read-only`, `trust-proxy`

---

## `config.json` 기본 스키마

```json
{
  "port": 3847,
  "basePath": "",
  "publicUrl": "",
  "trustProxy": false,
  "roots": [],
  "activeRoot": "",
  "allowWrite": true,
  "allowShell": true,
  "git": {
    "allowPush": true,
    "allowedGitEmails": []
  },
  "shieldSecrets": true,
  "forceReadOnlyAnnotations": false,
  "keepAwake": true,
  "auth": {
    "magicLinkEnabled": true,
    "bearerEnabled": true,
    "oauthEnabled": true,
    "extraRedirectHosts": []
  },
  "relay": {},
  "snapCompact": {
    "enabled": true,
    "mode": "mcp_image",
    "frameSize": 2048,
    "minTokens": 3000,
    "minSavingsPct": 10
  }
}
```

---

## 환경 변수

| 변수명 | 용도 |
|--------|------|
| `WEBJJONKU_PROFILE` | `--profile` 미지정 시 사용할 프로필 이름 |
| `WEBJJONKU_KEY` | 고정 Magic Link / Bearer 키 (`24`바이트 이상); 도구 자식 프로세스에서는 자동 제거 |
| `WEBJJONKU_RELAY_TOKEN` | `webjjonku relay` 서버 및 Hub `--relay` 클라이언트 공유 인증 토큰; 자식 프로세스에서는 자동 제거 |
| `WEBJJONKU_RELAY_BASE_PATH` | `webjjonku relay`의 기본 `--base-path` |
| `PORT` | `--listen` 미지정 시 `webjjonku relay`가 사용할 포트 |

---

## `Dockerfile.relay`로 릴레이 컨테이너 배포

전용 멀티스테이지 순수 Go 컨테이너 이미지(`gcr.io/distroless/static-debian12:nonroot`)를 빌드해 실행합니다.

```bash
docker build -f Dockerfile.relay -t webjjonku-relay:latest .

docker run --rm -p 8080:8080 \
  -e WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  -e WEBJJONKU_RELAY_BASE_PATH="/jjonku" \
  webjjonku-relay:latest
```

앞단에 HTTPS 종료 리버스 프록시(Caddy, Nginx, Fly.io, Cloud Run 등)를 연결하고 `GET <basePath>/healthz`로 상태를 확인할 수 있습니다.
