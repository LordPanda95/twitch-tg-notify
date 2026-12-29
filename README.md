# twitch-tg-notify

[![CI](https://github.com/LordPanda95/twitch-tg-notify/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/LordPanda95/twitch-tg-notify/actions/workflows/ci.yml)
[![Релиз](https://img.shields.io/github/v/release/LordPanda95/twitch-tg-notify?label=релиз)](https://github.com/LordPanda95/twitch-tg-notify/releases)
[![Лицензия](https://img.shields.io/github/license/LordPanda95/twitch-tg-notify?label=лицензия)](LICENSE)

Telegram-бот для стримеров. Когда на Twitch начинается стрим, бот публикует в Telegram-канале пост со скриншотом и кнопками, обновляет его во время эфира и удаляет после окончания.

Один экземпляр обслуживает до 100 профилей. Стримеры подключаются сами и настраивают всё кнопками в Telegram.

```text
┌──────────────────────────────┐
│       скриншот стрима        │
└──────────────────────────────┘
🔴 Стрим начался!
my_channel — Проходим игру до конца
🎮 Название игры

[      ▶️ Смотреть стрим       ]
[ 🎯 3 500 / 10 000 ₽ (35%)    ]
```

- [Возможности](#возможности)
- [Установка](#установка)
- [HTTPS](#https)
- [Настройки](#настройки)
- [Обновление](#обновление)
- [Резервные копии](#резервные-копии)
- [Логи](#логи)
- [Безопасность](#безопасность)
- [Разработка](#разработка)

## Возможности

**Посты о стримах**

- Один пост на стрим, даже если трансляция ненадолго прервалась или бот перезапустился.
- Скриншот, название, категория и прогресс цели обновляются примерно раз в 5 минут.
- Стрим считается законченным после 12 минут без эфира. Тогда бот удаляет пост, а если удалить нельзя, меняет подпись на «Стрим завершён» и убирает кнопки.
- Пока скриншота нет, в посте запасная картинка: своя или стандартная.
- Пост, удалённый вручную, до конца стрима не публикуется снова.

**Донаты**

- Вход в [Donatty](https://donatty.com) по кнопке: бот сам берёт ссылку на донат и показывает прогресс активной цели.
- Без Donatty можно указать любую ссылку на донат или обойтись без неё.

**Настройка в Telegram**

- Мастер подключения: Twitch, канал, донат, предпросмотр, включение. Его можно прервать и продолжить позже.
- Свой текст поста с разметкой Telegram HTML и переменными:

  | Переменная | Значение |
  |---|---|
  | `{stream}` | «Имя канала — название стрима» со ссылкой на Twitch |
  | `{channel}` | Имя канала |
  | `{title}` | Название стрима |
  | `{game}` | Категория |
  | `{url}` | Адрес канала текстом |

- Изменения сразу применяются к опубликованному посту.
- До 5 профилей у одного пользователя.

**Роли**

| Действие | Владелец | Администратор |
|---|:---:|:---:|
| Текст, запасная картинка, прогресс цели, предпросмотр | ✅ | ✅ |
| Включить и выключить бота | ✅ | ✅ |
| Twitch, Telegram-канал, Donatty, ссылка на донат | ✅ | — |
| Администраторы, передача владения, удаление профиля | ✅ | — |

Администратора приглашают одноразовой ссылкой, она действует 24 часа.

**Панель оператора**

Оператор — тот, кто разворачивает бота. Ему доступны статистика, список профилей с поиском, блокировка, снятие поста, рассылка владельцам, закрытие регистрации и резервная копия. Бот сам пишет ему о сбоях Twitch, Telegram и Donatty, о нехватке места на диске и неудачной копии.

## Установка

Понадобятся сервер с Docker Compose 2.24 или новее и домен, который на него ведёт. Боту с прокси хватает примерно 150 МБ памяти, это оценка. Для сборки образа из исходников нужно больше: на слабом сервере берите [готовый образ](#готовый-образ).

Серверу нужен исходящий доступ к `api.telegram.org`, `id.twitch.tv`, `api.twitch.tv`, `static-cdn.jtvnw.net` и `api.donatty.com`.

### 1. Бот в Telegram

Отправьте [@BotFather](https://t.me/BotFather) команду `/newbot` и сохраните токен.

### 2. Приложение Twitch

Создайте приложение в [консоли Twitch](https://dev.twitch.tv/console/apps):

- **OAuth Redirect URL:** `https://bot.example.com/oauth/twitch/callback`
- **Client Type:** Confidential

Сохраните Client ID и Client Secret.

### 3. Приложение Donatty (необязательно)

Без него бот работает, но кнопки подключения Donatty не будет, а ссылку на донат стримеры укажут вручную.

Создайте публичное приложение типа «На сервере» в [кабинете Donatty](https://streamer.donatty.com/developers):

- **Адрес возврата:** `https://bot.example.com/oauth/donatty/callback`
- **Политика конфиденциальности:** `https://bot.example.com/privacy`

Пока Donatty не проверил приложение, подключиться могут не больше 10 стримеров. Проверку запрашивают через поддержку, после неё измените `DONATTY_MAX_CONNECTIONS`.

### 4. Настройка и запуск

```bash
git clone https://github.com/LordPanda95/twitch-tg-notify.git
cd twitch-tg-notify
cp .env.example .env
chmod 600 .env
openssl rand -hex 32   # значение для ENCRYPTION_KEY
```

Заполните `.env`:

| Переменная | Значение |
|---|---|
| `TELEGRAM_BOT_TOKEN` | Токен от @BotFather |
| `TWITCH_CLIENT_ID`, `TWITCH_CLIENT_SECRET` | Приложение Twitch |
| `DONATTY_CLIENT_ID`, `DONATTY_CLIENT_SECRET` | Приложение Donatty или пусто |
| `PUBLIC_URL` | `https://bot.example.com`, без `/` в конце |
| `ENCRYPTION_KEY` | Результат `openssl rand -hex 32` |

> [!IMPORTANT]
> Сохраните `ENCRYPTION_KEY` отдельно от сервера и резервных копий. Если его потерять, стримерам придётся заново подключить Donatty.

Запустите бота:

```bash
docker compose up -d
docker compose ps     # состояние должно стать healthy
docker compose logs -f
```

Затем настройте [HTTPS](#https): без него не работает вход в Twitch и Donatty.

### 5. Панель оператора

Отправьте боту `/start` и откройте `Помощь`: внизу указан ваш Telegram ID. Впишите его в `OPERATOR_TELEGRAM_ID` и ещё раз выполните `docker compose up -d`. В главном меню появится кнопка `🛠 Оператор`.

### Готовый образ

Образы для `linux/amd64` и `linux/arm64` публикуются вместе с [релизами](https://github.com/LordPanda95/twitch-tg-notify/releases). Чтобы не собирать образ на сервере, создайте рядом с `compose.yaml` файл `compose.override.yaml`:

```yaml
services:
  bot:
    image: ghcr.io/lordpanda95/twitch-tg-notify:0.1.0
    build: !reset null
```

Остальные команды не меняются.

## HTTPS

Бот слушает только `127.0.0.1:8080`, HTTPS обеспечивает прокси на том же сервере. Пример для [Caddy](https://caddyserver.com), который сам получает сертификат:

```caddyfile
bot.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

Подойдёт и любой другой прокси. Не включайте в нём запись адресов запросов: в адресах страниц возврата приходят коды OAuth.

Проверка: `https://bot.example.com/healthz` отвечает кодом 200.

Входящие соединения нужны только для входа в Twitch и Donatty и страницы `/privacy`. Обновления Telegram бот получает сам, webhook не используется.

## Настройки

Обязательные переменные перечислены в разделе [«Установка»](#4-настройка-и-запуск). Остальные можно не менять:

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `OPERATOR_TELEGRAM_ID` | пусто | Telegram ID оператора, без него панель выключена |
| `DONATTY_MAX_CONNECTIONS` | `10` | Лимит подключений Donatty, `0` — без лимита |
| `MAX_PROFILES` | `100` | Сколько всего профилей, не больше 100 |
| `MAX_PROFILES_PER_USER` | `5` | Сколько профилей у одного владельца |
| `POLL_INTERVAL_SECONDS` | `60` | Как часто проверять Twitch |
| `POST_UPDATE_INTERVAL_SECONDS` | `300` | Как часто обновлять пост |
| `OFFLINE_CONFIRMATIONS` | `12` | Сколько проверок подряд без стрима считать его концом |
| `APP_TIMEZONE` | `Europe/Moscow` | Часовой пояс для меню и ежедневной копии |
| `LOG_LEVEL` | `INFO` | `DEBUG`, `INFO`, `WARN` или `ERROR` |
| `LOG_FORMAT` | `json` | `json` или `text` |
| `HTTP_LISTEN` | `:8080` | Адрес веб-сервера. `compose.yaml` задаёт его сам |
| `DATABASE_PATH` | `/data/bot.db` | Файл базы |
| `BACKUP_DIR` | `/data/backups` | Каталог резервных копий |

После изменения `.env` выполните `docker compose up -d`. Если переменная задана неверно, бот не запустится и назовёт её в логе.

> [!WARNING]
> С одним токеном Telegram может работать только один экземпляр бота.

## Обновление

Из исходников:

```bash
git pull
docker compose up -d --build
```

С готовым образом: измените версию в `compose.override.yaml` и выполните

```bash
docker compose pull
docker compose up -d
```

База обновляется при запуске, перед этим бот делает копию `pre-migration-*.db`. Чтобы вернуться на старую версию после изменения базы, остановите бота, верните прежнюю версию и [восстановите](#восстановление) эту копию.

## Резервные копии

Бот копирует базу каждый день в 04:00 в `/data/backups` и хранит 7 последних копий. Время в именах файлов — UTC. Сделать копию сейчас можно в панели оператора.

> [!WARNING]
> Копии лежат в том же томе Docker, что и база. `docker compose down -v` удалит всё вместе, поэтому регулярно забирайте их на другую машину.

```bash
docker compose cp bot:/data/backups ./backups
```

### Восстановление

`ENCRYPTION_KEY` должен быть тем же, что и при создании копии.

```bash
# Какие копии есть
docker run --rm -v twitch-tg-notify_data:/data alpine ls -l /data/backups

# Подставьте имя нужной копии
BACKUP=bot-20260101-010000.000.db

docker compose stop bot
docker run --rm -e BACKUP="$BACKUP" -v twitch-tg-notify_data:/data alpine sh -euc '
  test -f "/data/backups/$BACKUP"
  mkdir -p /data/before-restore
  for f in /data/bot.db /data/bot.db-wal /data/bot.db-shm; do
    if [ -e "$f" ]; then mv "$f" /data/before-restore/; fi
  done
  cp "/data/backups/$BACKUP" /data/bot.db
  chown 65532:65532 /data/bot.db
  chmod 600 /data/bot.db
'
docker compose up -d
```

Прежняя база останется в `/data/before-restore`. Повторное восстановление её перезапишет.

## Логи

Бот пишет в stdout по одной записи JSON на строку, это удобно для Grafana Loki:

```json
{"time":"2026-01-01T09:15:30.123Z","level":"INFO","msg":"post updated","component":"monitor","event":"post_updated","profile_id":17,"duration_ms":182}
```

Метками Loki делайте только `level` и `component`, остальное оставьте полями. Пример запроса, если настроены эти метки:

```logql
{component="monitor"} | json | event="post_publish_failed"
```

Токены, коды OAuth, имена пользователей и тексты сообщений в логи не попадают.

<details>
<summary><b>Все события</b></summary>

**`main` — запуск и получение обновлений**

| Событие | Значение |
|---|---|
| `bot_starting`, `bot_stopping`, `bot_stopped` | Запуск и остановка |
| `bot_failed` | Бот завершился с ошибкой |
| `storage_ready`, `storage_close_failed` | База открыта, не удалось её закрыть |
| `donatty_recover_failed` | Не удалось восстановить состояние Donatty после перезапуска |
| `telegram_polling_started`, `telegram_polling_failed` | Обновления Telegram приходят, не приходят |
| `telegram_decode_failed` | Не удалось разобрать ответ Telegram |
| `update_panic` | Сбой при обработке обновления |

**`monitor` — стримы и посты**

| Событие | Значение |
|---|---|
| `stream_started`, `stream_ended` | Начало и конец стрима |
| `post_published`, `post_updated`, `post_removed` | Пост опубликован, обновлён, убран |
| `post_gone` | Поста уже нет в канале |
| `post_publish_failed`, `post_update_failed`, `post_remove_failed` | Не удалось опубликовать, обновить, убрать пост |
| `post_outcome_unknown` | Ответ Telegram потерян, возможен дубль |
| `post_render_failed` | Не удалось собрать текст поста |
| `rights_lost`, `rights_restored`, `rights_not_saved` | Права в канале пропали, вернулись, не сохранились в базе |
| `goal_failed`, `preview_failed` | Не получена цель Donatty, скриншот |
| `poll_failed` | Не удалось получить профили или стримы |
| `profile_failed` | Не удалось обработать профиль |
| `profile_deleted` | Профиль удалён |
| `login_update_failed` | Не сохранён новый ник Twitch |
| `notice_failed` | Не доставлено сообщение владельцу или администраторам |
| `error_not_recorded` | Ошибка не записана в журнал |

**`publisher` — запросы к Telegram**

| Событие | Значение |
|---|---|
| `telegram_rate_limited` | Telegram попросил подождать |
| `telegram_unauthorized` | Telegram не принял токен бота |
| `telegram_request_rejected`, `telegram_request_failed` | Запрос отклонён, не выполнен |

**`twitch`**

| Событие | Значение |
|---|---|
| `twitch_token_renewed` | Получен новый токен приложения |
| `twitch_request_retried` | Запрос повторяется |
| `twitch_revoke_failed` | Не отозван токен стримера после входа |

**`donatty`**

| Событие | Значение |
|---|---|
| `donatty_connected`, `donatty_disconnected` | Подключение, отключение |
| `donatty_connect_failed` | Не удалось подключить |
| `donatty_reconnect_required` | Доступ пропал, нужно подключить заново |
| `donatty_tokens_refreshed`, `donatty_refresh_postponed` | Токены обновлены, обновление отложено |
| `donatty_tokens_not_saved`, `donatty_status_not_saved` | Не сохранены токены, состояние подключения |
| `donatty_refresh_cancel_failed` | Не снята отметка о начатом обновлении токенов |
| `donatty_client_rejected` | Donatty не принял данные приложения |
| `donatty_revoke_failed` | Не отозван доступ |
| `donatty_notice_failed` | Владелец не узнал о потере доступа |

**`web` — вход и страницы**

| Событие | Значение |
|---|---|
| `web_started`, `web_stopped`, `web_server_error` | Работа веб-сервера |
| `web_request` | Запрос обработан, только при `DEBUG` |
| `web_overloaded` | Слишком много одновременных запросов |
| `web_panic`, `web_render_failed` | Сбой обработчика, страницы |
| `web_bad_public_url` | `PUBLIC_URL` не подходит |
| `health_check_failed` | Проверка состояния не прошла |
| `bot_username_failed` | Не удалось узнать имя бота |
| `login_started`, `login_completed`, `login_failed` | Вход начат, завершён, не удался |
| `login_rejected` | Вход отклонён, причина в поле `reason` |
| `login_store_failed`, `login_save_failed` | Ошибка базы при входе |

**`menu` — действия пользователей**

| Событие | Значение |
|---|---|
| `profile_created`, `profile_enabled`, `profile_disabled` | Профиль создан, включён, выключен |
| `twitch_connected`, `channel_connected` | Привязан Twitch, Telegram-канал |
| `admin_added`, `admin_removed`, `owner_changed` | Изменились администраторы, владелец |
| `preview_sent` | Отправлен предпросмотр |
| `access_denied` | Действие запрещено |
| `post_not_changed` | Настройка сохранена, пост не обновлён |
| `donatty_not_revoked` | Не отозван доступ к Donatty |
| `message_failed` | Не отправлено сообщение |
| `chat_member_failed` | Не обработано изменение прав в канале |
| `menu_failed`, `operator_failed` | Ошибка меню, панели оператора |

**`operator` — панель и фоновые задачи**

| Событие | Значение |
|---|---|
| `operator_action`, `operator_log_failed` | Действие оператора, оно не записано в журнал |
| `operator_notice_failed` | Не доставлено уведомление оператору |
| `service_down`, `service_up` | Внешний сервис недоступен, снова работает |
| `backup_created`, `backup_failed` | Резервная копия |
| `broadcast_finished` | Рассылка закончена |
| `draft_deleted` | Удалён незаконченный профиль |
| `job_failed` | Ошибка фоновой задачи, название в поле `job` |
| `post_not_changed` | Не удалось изменить пост |
| `notice_failed`, `message_failed` | Не доставлено сообщение владельцу |
| `user_update_failed` | Не обновлены данные пользователя |

</details>

## Безопасность

- Токены Donatty хранятся в базе зашифрованными (AES-256-GCM).
- Токен Twitch нужен, только чтобы подтвердить канал. Бот сразу отзывает его и не хранит.
- В Donatty бот читает профиль и цели. Доступа к донатам и деньгам у него нет.
- Права проверяются на сервере при каждом нажатии, данные кнопок считаются недоверенными.
- Контейнер работает не от root, с файловой системой только для чтения.

Какие данные хранит бот и как их удалить, описано на странице `/privacy`.

Не публикуйте уязвимости и токены в issues.

## Разработка

Нужна версия Go из [`go.mod`](go.mod). Требования описаны в [SPEC.md](SPEC.md).

```bash
go build ./...
go test -race ./...
golangci-lint run
govulncheck ./...
gitleaks git .
```

**Выпуск версии:** добавьте раздел в [CHANGELOG.md](CHANGELOG.md) и отправьте тег `v1.2.3`. GitHub Actions выполнит проверки, опубликует образ и создаст релиз. Тег `v1.2.3-rc.1` создаёт предварительный релиз, метка образа `latest` при этом не меняется.

## Лицензия

[MIT](LICENSE)
