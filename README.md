# assets-downloader

Утилита для загрузки недостающих ресурсов локального сайта по запросу nginx.


## Быстрый старт

Для сборки нужен Go 1.25 или новее. Из корня проекта выполните команды ниже.
Пример использует временный каталог и не затрагивает пользовательские настройки.

```sh
work=$(mktemp -d)
go build -o "$work/assets-downloader" .
"$work/assets-downloader" version
"$work/assets-downloader" init --config "$work/config.yaml"
"$work/assets-downloader" validate --config "$work/config.yaml"
"$work/assets-downloader" sites --config "$work/config.yaml"
```

Без параметра `--config` утилита читает `~/.config/assets-downloader/config.yaml`.
Команда `init` создаёт пустой список сайтов и каталог `sites.d` рядом с основным файлом.
Повторный запуск сохраняет существующий файл и завершается с ошибкой.

## Добавление сайта

Создайте файл `sites.d/example.yaml` рядом с основной конфигурацией.

```yaml
sites:
  example.dev.local:
    aliases: [www.example.dev.local]
    source: https://example.org
    paths:
      /upload/: /Users/developer/web/example/upload
    exclude: [/upload/private/]
```

Укажите абсолютный путь к локальному каталогу. Для единственного раздела
`/upload/` вместо `paths` можно задать поле `upload` с путём к каталогу.
Файлы сайтов с расширениями `.yaml` и `.yml` используют тот же ключ `sites`,
что и основной файл. Домены и алиасы должны быть уникальными.

Команда `validate` проверяет структуру и значения настроек без подключения
к источнику. Команда `sites` выводит основные домены в алфавитном порядке.

## Запуск HTTP-сервера

После добавления сайта запустите службу в первом терминале.

```sh
"$work/assets-downloader" serve --config "$work/config.yaml"
```

По умолчанию сервер слушает `127.0.0.1:8090`. Адрес задаётся полем `listen`
в основном YAML. Во втором терминале подставьте путь к существующему изображению
и основной домен из настроек сайта.

```sh
curl -I -H 'Host: example.dev.local' http://127.0.0.1:8090/upload/photo.jpg
curl -f -H 'Host: example.dev.local' 'http://127.0.0.1:8090/upload/photo.jpg?w=100' -o /tmp/photo.jpg
```

HEAD проверяет источник без записи. GET возвращает изображение и сохраняет
его в каталоге раздела с исходным относительным путём, включая `resize_cache`.
Параметры запроса отбрасываются. Остальные методы получают 405.
Используйте доверенный источник. Проверка содержимого файлов ещё в разработке.

## Проверки

```sh
go test -cover ./...
go vet ./...
```
