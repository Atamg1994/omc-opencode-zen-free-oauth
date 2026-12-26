# Changelog

## v0.2.2 — credential `proxy_url` support

- Requests follow the credential's `proxy_url`, then CPA's global proxy. Chat
  requests used to connect to opencode.ai directly, and model discovery and token
  refresh only followed the global proxy.

## v0.2.1 — Android device-flow sign-in and email identities

- The plugin finishes a device sign-in on its own: a background watcher polls
  OpenCode and writes the finished credential into CPA's auth directory. On a
  phone the WebView panel is navigated to opencode.ai (or frozen) while the code
  is approved, so the panel poll never returns and the dialog used to wait
  forever with no account saved.
- The sign-in window now follows the device code lifetime (`expires_in`, 10 min)
  plus a 2-minute grace instead of being cut at 5 minutes.
- Auth ids and file names are the account email
  (`opencode-zen-oauth-<email>.json`), like the neighbouring plugins, with the
  credential label also set to the email. The token hash remains only as a
  fallback when the email lookup fails.
- The desktop-only `return_window` parameter is no longer added to the
  verification URL.

## v0.2.0 — отдельный плагин `OpenCode Zen Free OAuth`

Форк выделен в самостоятельный плагин, чтобы не дублировать и не занимать id
оригинального `omc-opencode-zen-free`:

- Новый plugin/store id и имя библиотеки: `omc-opencode-zen-free-oauth`
  (`omc-opencode-zen-free-oauth.so` / `.dll` / `.dylib`, ассеты
  `omc-opencode-zen-free-oauth_<version>_<goos>_<goarch>.zip`).
- Новый provider key CPA: `opencode-zen-free-oauth` (тип auth-файла,
  `oauth_provider`, identifier executor/quota, префикс auth-файлов
  `opencode-zen-oauth-`).
- Миграция: старые auth-файлы `"type": "opencode-zen-free"` по-прежнему
  принимаются и переписываются под новый provider key без повторного входа.
- Имя плагина: `OpenCode Zen Free OAuth`, автор `Atamg1994`, репозиторий
  `Atamg1994/omc-opencode-zen-free-oauth`.
- Кэш списка моделей: `.opencode-zen-free-oauth-models.json`.
- Добавлен `registry.json` в корне для подключения через `plugins.store-sources`.

## v0.1.5 — personal OAuth + OpenCode Desktop 2.6.7 emulation

Форк плагина `omc-opencode-zen-free` (позже переименован в
`omc-opencode-zen-free-oauth`) для CLIProxyAPI / EasyCLIProxyAPI.
Заменяет общий публичный токен `Bearer public` на личный OAuth-токен аккаунта
OpenCode и приводит исходящие запросы к точному виду OpenCode Desktop 2.6.7.

### Авторизация

- Полностью убран зашитый `Bearer public`.
- Встроенный OAuth device-flow OpenCode:
  - `POST https://opencode.ai/console/auth/device/code` с `client_id: "opencode-desktop"`
    и `supports_org_scope: true`;
  - ссылка входа в формате десктопа:
    `https://opencode.ai/console/device?user_code=XXXX-XXXX&client_id=opencode-desktop&return_window=<28 base62>`;
  - опрос `auth/device/token` (`grant_type=urn:ietf:params:oauth:grant-type:device_code`).
- Хранение и чтение токена: SQLite `~/.local/share/opencode/opencode.db`
  (`credential`, `integration_id='opencode'`), `auth.json`, env
  `OPENCODE_ACCESS_TOKEN` / `OPENCODE_REFRESH_TOKEN`, либо явный `auth_file`.
- Автоматический refresh `access_token` по `refresh_token` с `sync.Mutex` и
  атомарной перезаписью хранилища (временный файл + `os.Rename`), запас 60 с до
  истечения (`expires` в миллисекундах).
- Убрана привязка к единственному публичному аккаунту при входе/инициализации.

### Заголовки OpenCode Desktop 2.6.7

- `User-Agent: opencode/latest/2.6.7/desktop` (версия берётся из
  `opencode_version`, по умолчанию `2.6.7`).
- `x-opencode-client: desktop`
- `x-opencode-session: ses_<26 alnum>` (стабильный на беседу/контекст)
- `Accept: */*`
- `Content-Type: application/json`
- Тело запроса сжимается gzip, добавляется `Content-Encoding: gzip` (как у
  десктопа).
- Запросы к `https://opencode.ai` идут через uTLS с Bun ClientHello (HTTP/1.1,
  фиксированный порядок заголовков OpenCode).

### Тело запроса и инструменты

- В системное сообщение обязательно вставляется `<env>`-блок OpenCode с
  `Working directory: ...` — перед первым чужим `<env>`-блоком агента.
- В `tools` всегда присутствует обязательный набор ядра OpenCode:
  `bash`, `edit`, `glob`, `grep`, `read`, `shell`, `write` (заглушки, если агент
  их не прислал).
- Все инструменты агента (кроме ядра) на время запроса переименовываются в
  нейтральные `tool_0`, `tool_1`, ...; при разборе ответа имена возвращаются
  обратно — и в потоковом SSE, и в non-stream `completion()`.
- `stream: true` отправляется всегда, даже если клиент запросил non-stream.

### Обрывы SSE и `inference_failed`

- Если upstream закрывает соединение (EOF) после полезного текста или
  tool-call, но до `data: [DONE]`, поток корректно завершается синтетическим
  `finish_reason: "stop"` (или `"tool_calls"`) и `[DONE]`.
- Ошибка прокси возвращается только если поток оборвался полностью пустым.
- В `completion()` (non-stream) отсутствие `[DONE]` при накопленном тексте или
  валидном tool-call не считается ошибкой.

### Сборка

- `c-shared` (`CGO_ENABLED=1`) для Windows amd64, Linux amd64 (Debian) и
  Linux arm64 (Debian/Android), кросс-сборка через zig.
