# Online Cinema: event streaming и аналитика (Go)

## Запуск

Из каталога `hw5`:

```bash
docker compose up --build -d
```

Для первого запуска нужны Docker и доступ к registry образов. Миграции ClickHouse и PostgreSQL, создание Kafka topic, регистрация Avro-схемы и создание S3 bucket выполняются автоматически. Проект использует RustFS как S3-совместимый аналог MinIO.

Адреса: producer `http://localhost:8080`, aggregator `http://localhost:8082`, ClickHouse `http://localhost:8123`, Schema Registry `http://localhost:8081`, Grafana `http://localhost:3000` (admin/admin), S3 API `http://localhost:9000`, S3 console `http://localhost:9001` (cinema/cinema-secret). Сервисы слушают только localhost хоста.

## Поток событий

`POST /events` принимает JSON, проверяет обязательные поля, enum, UUID, UTC timestamp и progress. Событие кодируется как Avro с Confluent wire envelope (magic byte + schema ID) и публикуется в `movie-events`. Ключ Kafka — `user_id`: все действия пользователя попадают в одну партицию и сохраняют порядок сессии. Topic имеет 3 партиции, replication factor 2, min ISR 1; producer использует `acks=all`, синхронное подтверждение и retry с exponential backoff. Схема регистрируется в Schema Registry под subject `movie-events-value`; ID и версия пишутся в лог.

Генератор в producer создаёт цепочки `VIEW_STARTED → VIEW_PAUSED → VIEW_RESUMED → VIEW_FINISHED`, иногда обрывает просмотр и добавляет `LIKED`/`SEARCHED`. Интервалы настраиваются `GENERATOR_INTERVAL`, `GENERATOR_STEP`; генератор отключается через `GENERATE_EVENTS=false`.

ClickHouse Kafka Engine читает `AvroConfluent` через Schema Registry, materialized view перекладывает данные в `raw_events`. Таблица партиционирована по месяцу, сортирована по `(event_date, event_id)`; `ReplacingMergeTree` и чтение `FINAL` защищают агрегаты от повторной доставки одинакового `event_id`.

Пример HTTP-запроса:

```bash
curl -X POST http://localhost:8080/events -H 'Content-Type: application/json' -d '{"event_id":"550e8400-e29b-41d4-a716-446655440000","user_id":"u-1","movie_id":"m-1","event_type":"VIEW_STARTED","timestamp":"2026-12-03T12:00:00Z","device_type":"TV","session_id":"s-1","progress_seconds":0}'
```

## Метрики и экспорт

Сервис aggregator отдельно читает `raw_events` из ClickHouse и использует `uniqExact`, `avgIf`, `countIf` и когортный запрос с датой первого `VIEW_STARTED`. Он материализует дневные метрики, топ фильмов и Day 0–7 retention в таблицы ClickHouse, затем записывает готовые метрики в PostgreSQL через `ON CONFLICT DO UPDATE`. Расписание задаёт `AGGREGATION_INTERVAL` (по умолчанию 5 минут). Вычисляется текущий и предыдущий день; при поздних событиях повторный цикл обновляет результаты. Retention D1/D7 для свежих когорт имеет предварительное значение 0 и обновляется по мере наступления соответствующего дня. Конверсия — `VIEW_FINISHED / VIEW_STARTED × 100` по дню события; среднее время — `avg(progress_seconds)` для завершений. Топ фильмов ранжируется по `VIEW_STARTED`.

После расчёта экспорт читает PostgreSQL и перезаписывает CSV по ключу `s3://movie-analytics/daily/YYYY-MM-DD/aggregates.csv`. Расписание обновляет файлы за последние восемь дней, чтобы D1/D7 попали в архив после созревания когорт; следующий цикл повторяет неудачный экспорт. Bucket создаётся автоматически.

```bash
curl -X POST 'http://localhost:8082/recalculate?date=2026-12-03'
curl -X POST 'http://localhost:8082/export?date=2026-12-03'
```

Grafana автоматически получает ClickHouse datasource и дашборд `Online Cinema Analytics`: cohort heatmap Day 0–7, DAU, конверсия, топ фильмов, среднее время просмотра. Панели читают только материализованные агрегаты.

## Тесты

```bash
make test                 # одной командой поднимает стек и запускает все Go-тесты
make test-unit            # быстрые Go-тесты без Docker
```

Интеграционный тест создаёт уникальный `event_id`, ждёт появления в ClickHouse и проверяет все поля; повторный запуск не зависит от старых данных. Для остановки: `docker compose down` (volumes с данными сохраняются).
