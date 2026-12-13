# Brigade Coder MCPB

Coder — MCP App для работы с проектом в правой панели Brigade. В интерфейсе пять
вкладок с активным состоянием через `aria-current`:

- **Проект** — три шаблона задачи, которые добавляются в черновик чата, и именованные
  web preview или terminal commands для запуска.
- **Цели** — до четырёх параллельных ACP-агентов в отдельных Git worktree.
- **Файлы** — дерево на `@pierre/trees` 1.3.0 с подгрузкой каталогов, поиском по уже
  загруженным путям и просмотром текста в readonly Monaco.
- **Git** — **Изменения** с отдельными группами для index, worktree и untracked files,
  а также **История** на `web-git-graph` 1.0.7.
- **Проверки** — сборки, тесты, логи и deployments для локального `HEAD` из
  аутентифицированного host/backend.

Штатный ACP-чат, история, composer, permissions, preview и PTY принадлежат host. Coder
не является отдельным клиентом и не меняет активную сессию. На mobile чат и панель Coder
располагаются один под другим.

Чтобы открыть Coder, в диалоге новой сессии выберите **Формат работы → Coder**. Проверка
результата: чат остаётся доступен, а справа или ниже него появляются вкладки Coder.
Смена Coder на CAD или **Без панели** доступна только в idle-состоянии. Brigade сохраняет
native session ID, разговор, workspace и контейнер, но переинициализирует адаптер с MCP
и developer instructions выбранной предметной области. Переключение вкладок Coder адаптер
не перезапускает.

Пустой workspace поддерживается сразу. После создания или клонирования проекта агент
вызывает `coder.select_project`; ручного выбора проекта в UI нет. Выбранный проект общий
для **Файлов**, **Git** и **Проверок**.

На вкладке **Проект** кнопки **Создать проект с нуля**, **Клонировать репозиторий** и
**Запустить текущий проект** вызывают `brigade.appendPrompt`. Шаблон только дополняет
штатный composer: пользователь проверяет и отправляет запрос сам. Кнопки **Открыть превью**
и **В терминал** открывают подготовленные агентом запуски. Ниже показаны до пяти файлов
из статуса Git с переходом к diff. Регистрация результата не запускает
сервер или команду; terminal command требует отдельного подтверждения в host.

На вкладке **Цели** создание цели запускает нового ACP-агента в отдельном Git worktree
от текущего `HEAD`. Чтобы запустить следующего агента, введите ещё одну задачу в списке
и нажмите **Запустить параллельно**. В сессии могут одновременно работать до четырёх агентов.
Чтобы уточнить задачу, откройте её в списке и нажмите **Уточнить**. Занятый агент получит
уточнение после текущего шага. В карточке можно остановить запуск, ответить на запрос
разрешения и вручную отметить работу завершённой. Файлы и Git открываются для worktree выбранной цели.

Worktree отделяет изменения цели от основной рабочей копии, но не является песочницей.
Coder не выполняет commit, merge, push или cleanup автоматически: остановка и ручное
завершение сохраняют ветку и файлы цели.

Вкладка **Файлы** запрашивает каталоги по мере раскрытия дерева, по 500 записей за запрос.
Корневой каталог загружается целиком, вложенные — постранично. Поиск (`⌘P` или `Ctrl+P` внутри панели) фильтрует только
загруженные пути. Один клик открывает preview-вкладку, двойной клик или **Закрепить**
сохраняет вкладку при открытии следующего файла. Coder читает до 1 MiB выбранного файла:
UTF-8 текст открывается в Monaco, а для бинарного или обрезанного файла виден явный статус.
Просмотр не сохраняет файлы. **В черновик** добавляет путь, а при выделении — путь и диапазон
строк; содержимое и запрос автоматически не отправляются. README, документы и исходники
не требуют terminal results с `cat`, `head` или `tail`.

В **Git** по умолчанию открыты **Изменения**. Список разделён на **В индексе**,
**Вне индекса** и **Новые файлы**; выбор файла показывает bounded diff. **В чат** добавляет
до 8 000 символов diff в composer без отправки, **Файл** открывает текущую версию в
**Файлах**. Раздел **История** сохраняет прежний `web-git-graph` с refs, working tree,
compare и file diff; diff отрисовывается через `diff2html`. Checkout, stage, commit и push
не поддерживаются.

**Проверки** относятся к commit, на который указывает локальный `HEAD`; незакоммиченные
правки не входят в запрос к GitHub или GitLab. UI открывает provider logs через host и для
ошибок может добавить диагностический запрос в composer. Данные загружаются при открытии
вкладки и по кнопке **Обновить**. Таймер обновляет только cooldown кнопки и не опрашивает
провайдера автоматически.

Сервер — `backend/cmd/brigade-coder`, Go SDK уже закреплён в `backend/go.mod`.
Зависимостей от `backend/internal`, отдельного Go module и нового backend dependency нет.

## Сборка

Требуются Bash, Go 1.26+, Node.js 20.19+ или 22.12+ (Docker: Node22), npm, Git и zip.
Python/uv не используются. Для `npm ci` и Go downloads нужен доступ к registry/module
cache. UI toolchain тот же, что у CAD; 3D/React dependencies не добавлены.

```bash
VERSION=v1.2.3 bash plugins/coder/build.sh
```

Без `VERSION` берётся последний достижимый Git tag. Без tag/явной версии сборка
завершается ошибкой, не подставляет фиктивную версию. В Docker source stage без `.git`
обязательно передавать `VERSION` из версии Brigade. Версия одна для manifest, Go
implementation и UI. Результат: **`plugins/coder/brigade-coder.mcpb`**.

Для source stage достаточно всего `plugins/`, `backend/go.mod`, `backend/go.sum`
и `backend/cmd/brigade-coder/`. Скрипт выполняет `npm ci`, `tsc --noEmit`, Vite singlefile
и `CGO_ENABLED=0 go build -mod=readonly`, затем zip. Поддерживает `GOOS`/`GOARCH`
для darwin/linux, один bundle на платформу/архитектуру. Runtime требует только
совместимый binary и Git; Node/npm на runtime не нужны.

UI устанавливает `@pierre/trees` 1.3.0, фиксирует `@web-git-graph/protocol` и
`@web-git-graph/web` на версии 1.0.7; per-file diff использует `diff2html` 3.4.56 из
lockfile. Сборка устанавливает зависимости через `npm ci`.

`ui/patches/@web-git-graph+web+1.0.7.patch` не заменяет граф. Он добавляет режим
`details-position="bottom"`, slot `file-preview` над нижней панелью details и событие её закрытия.
Тот же patch уточняет CSS-селектор для ширины до 760 px, чтобы заголовки скрытых колонок
не занимали вторую строку. `patch-package` применяет patch при `npm ci` и завершает установку
ошибкой, если он перестал применяться. При обновлении библиотеки проверьте оба режима
компоновки и narrow-panel regression; удалите patch, если изменения вошли в upstream.

UI собирается без CDN. CSP разрешает `worker-src blob:` для Monaco и `font-src data:`
для встроенных шрифтов; `connect-src` и `frame-src` остаются `none`.

## Проверка

```bash
env -u GOROOT go -C backend test ./cmd/brigade-coder
env -u GOROOT go -C backend test -race ./cmd/brigade-coder
env -u GOROOT go -C backend vet ./cmd/brigade-coder
VERSION=v1.2.3 bash plugins/coder/build.sh
brigade plugin validate plugins/coder/brigade-coder.mcpb
```

Тесты покрывают shared state двух процессов, upsert, corruption/cancellation,
MCP resource/tools/error responses, Git argv/pathspec, merge-base + uncommitted,
проект в подкаталоге, bounded untracked text/binary/symlink и запрет Git filters.

Ручная проверка host: три шаблона на вкладке **Проект** дополняют composer без отправки;
web preview открывается через host, а terminal command не запускается до подтверждения.
В **Целях** создание должно запустить отдельного ACP-агента в новом worktree от `HEAD`;
проверьте четыре параллельных запуска и отказ от пятого, уточнение, `stop`, `decide`,
`finish` и переходы к файлам и Git цели. `stop` и `finish` не должны выполнять merge или
удалять worktree.
В **Файлах** каталоги догружаются при раскрытии, следующая страница добавляется к дереву,
поиск не выдаёт незагруженные пути, одинарное открытие заменяет preview-вкладку, а
закреплённая вкладка сохраняется. Текст нельзя изменить; для binary и файла больше 1 MiB
виден статус; выделение добавляет в composer путь и точные строки без отправки.

В **Git → Изменения** проверьте отдельные группы index, worktree и untracked, переход
**Файл** в проводник и добавление diff в composer. В **Истории** проверьте refs, working
tree, выбор commit, compare и per-file diff через `diff2html`; ошибка, отмена и смена
`projectPath` не должны оставлять устаревший diff. Git UI не предлагает checkout, stage,
commit или push. В **Проверках** должен отображаться локальный `HEAD`; логи открываются
через host, диагностика ошибки только дополняет composer, а ожидание cooldown не вызывает
provider request. Отсутствие интеграции или runs не показывается как успешная проверка.

Регистрация результата с тем же именем обновляет открытый preview без смены фокуса.
Terminal registration/update не запускает и не перезапускает команду; после exit shell и
WebSocket закрываются, а вкладка, вывод и exit code остаются до ручного закрытия. Reconnect
не повторяет команду.

Согласованные имена, shapes, capability handshake и ограничения безопасности:
[HOST_API.md](HOST_API.md).

## Проверка UI без агента

После `npm --prefix plugins/coder/ui run build` запустите `node plugins/coder/ui/test/preview.mjs`.
На `http://127.0.0.1:5194/` откроется пустая сессия, на `/?project` пример с файлами,
изменениями и упавшей проверкой. Используется AppBridge с тестовыми ответами вместо
доступа к рабочему каталогу, чату и провайдеру CI. Для автоматической проверки
запустите из корня `node plugins/coder/ui/test/run.mjs` с установленными зависимостями
`scripts/screenshots` и Chromium для Playwright.

## Browser smoke реального bundle

После сборки `node plugins/coder/smoke-browser.mjs` распаковывает bundle во временный
каталог и выводит loopback URL. Используются настоящий MCP binary, официальный
stdio Client и browser AppBridge/PostMessageTransport, без ACP и mock MCP protocol.
`?connect=before` подключает host до назначения iframe `srcdoc`;
`?connect=load` воспроизводит прежний порядок host с риском потери раннего `ui/initialize`.
`window.audit` содержит порядок load/connect/MCP messages. Capability проверок объявлена,
но fixture разрешает только read-only Coder tools: empty workspace не должен вызывать
provider API. Fixture не использует установленный bundle cache или рабочий
сервер Brigade. Проверять нужно именно свежесобранный архив: повторная версия не
обновляет immutable cache установленного плагина автоматически.
