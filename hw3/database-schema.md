# Flight Booking — UML-схема баз данных

```mermaid
%%{init: {
    "themeVariables": {
        "fontSize": "20px",
        "primaryTextColor": "#263238",
        "lineColor": "#37474F"
    },
    "class": {
        "useMaxWidth": false,
        "padding": 20,
        "nodeSpacing": 70,
        "rankSpacing": 90
    }
}}%%
classDiagram
    direction LR

    namespace FlightDB {
        class airlines {
            <<table>>
            +bigint id PK
            +text name UK
        }

        class flights {
            <<table>>
            +bigint id PK
            +bigint airline_id FK
            +text flight_number
            +char3 origin
            +char3 destination
            +timestamptz departure_time
            +timestamptz arrival_time
            +integer total_seats
            +integer available_seats
            +bigint price
            +text status
        }

        class seat_reservations {
            <<table>>
            +bigint id PK
            +bigint flight_id FK
            +bigint booking_id UK
            +integer seat_count
            +text status
        }
    }

    namespace BookingDB {
        class bookings {
            <<table>>
            +bigint id PK
            +text user_id
            +bigint flight_id
            +text passenger_name
            +text passenger_email
            +integer seat_count
            +bigint total_price
            +text status
            +timestamptz created_at
        }
    }

    airlines "1" --> "0..*" flights : airline_id
    flights "1" --> "0..*" seat_reservations : flight_id

    bookings ..> flights : flight_id через gRPC
    bookings ..> seat_reservations : id = booking_id через gRPC
```

## Ограничения

### `flights`

- `origin` и `destination` — IATA-коды формата `[A-Z]{3}`;
- `origin <> destination`;
- `arrival_time > departure_time`;
- `0 <= available_seats <= total_seats`;
- `total_seats > 0`, `price > 0`;
- уникальная комбинация `flight_number` и даты вылета UTC;
- `status`: `SCHEDULED`, `DEPARTED`, `CANCELLED`, `COMPLETED`.

### `seat_reservations`

- `booking_id` уникален и больше нуля;
- `seat_count > 0`;
- `status`: `ACTIVE`, `RELEASED`, `EXPIRED`.

### `bookings`

- `user_id`, `passenger_name` и `passenger_email` не пустые;
- `flight_id > 0`, `seat_count > 0`, `total_price > 0`;
- `status`: `CONFIRMED`, `CANCELLED`.

## Почему схема соответствует 3NF

Каждая таблица описывает одну сущность, а неключевые поля зависят только от
первичного ключа своей таблицы. Название авиакомпании хранится только в
`airlines`, поэтому оно не дублируется в каждой записи `flights`.

Пунктирные связи являются логическими: базы данных принадлежат разным
микросервисам, поэтому PostgreSQL-внешние ключи между ними не создаются.
