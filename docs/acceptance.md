# Приёмка первой версии

Проверка [спецификации #1](https://github.com/markiros/assets-downloader/issues/1)
для [задачи #25](https://github.com/markiros/assets-downloader/issues/25).
Номера в таблице соответствуют пользовательским историям. Файлы тестов
лежат в корне проекта.

| Истории | Что проверено | Подтверждение |
| --- | --- | --- |
| 1–4 | Первый GET, путь resize_cache, выдача с диска при остановленной службе и повторная загрузка после удаления | server_test.go, nginx_test.go |
| 5–6 | Алиасы, общий кеш сайта, предупреждение о разных источниках и первая копия при обоих порядках публикации | multisite_test.go, nginx_download_test.go |
| 7–8 | Разделы, исключения, явные списки расширений, отказ до обращения к источнику, MIME, подмена содержимого и проверка структуры | nginx_test.go, multisite_test.go, server_test.go, documents_test.go, audio_archive_test.go, video_test.go |
| 9 | Кодирование пути, вложенные ссылки, каталоги, атомарность и отсутствие перезаписи | source_test.go, storage_test.go, nginx_download_test.go |
| 10 | Basic Auth, изоляция заголовков, разрешённый CDN и граница пяти переходов | source_test.go |
| 11 | HEAD без записи, метаданные готовой копии и повторная проверка после очереди | server_test.go, range_test.go |
| 12–14 | Объединение, лимит процесса, единицы размера, наследование, таймаут очереди и попыток, GET и HEAD до и на границе TTL при одном и двух местах | concurrency_test.go, limits_test.go, reload_test.go |
| 15 | Коды HTTP, число попыток, обрывы и очистка временных файлов | errors_test.go, server_test.go, documents_test.go |
| 16 | CLI, version без чтения YAML, фрагмент URL, восстановление после ошибки настроек, сохранение активных загрузок и выборочный сброс кеша | main_test.go, reload_test.go, integration_test.go |
| 17 | Генерация include, фильтры, первый и повторный Range, отключение клиента, совпадение с файлом | nginx_test.go, nginx_download_test.go, range_test.go, video_test.go |
| 18 | Установка, состояние, остановка, запуск, перезапуск, удаление и примеры описаний служб | integration_test.go, service_test.go |
| 19 | Локальные health и stats, счётчики, уровни логов и отсутствие секретов | monitoring_test.go, range_test.go |
| 20 | Форматы и архитектуры четырёх сборок, запуск на текущей платформе | scripts/check-builds.sh и проверка архива ниже |

## Проверка опубликованной сборки

[Go CI для ed79b98](https://github.com/markiros/assets-downloader/actions/runs/49192161314)
прошёл на Linux с nginx и пользовательским systemd. Из архива этого запуска
проверены через file все четыре комбинации macOS и Linux с AMD64 и ARM64.
На macOS ARM64 во временном HOME выполнены version, init, validate, sites
и nginx. После добавления YAML из README число сайтов изменилось с нуля
до одного. В сгенерированном файле проверены try_files и разрешение mp4.

Локально прошли sh scripts/check.sh с покрытием 83,3 % и отдельный запуск
с ASSETS_TEST_SERVICE=1 и -count=1 для TestServiceBinaryUsesIsolatedName,
TestNginxServesLocalCopyWhileDownloaderIsStoppedAndRefetchesAfterRemoval
и TestNginxDownloadsThroughGeneratedSites. Проверен реальный launchd.
