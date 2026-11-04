package flight

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"time"

	pb "flightbooking/api/flightv1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Server struct {
	pb.UnimplementedFlightServiceServer
	db    *pgxpool.Pool
	cache *Cache
}

func NewServer(db *pgxpool.Pool, cache *Cache) *Server { return &Server{db: db, cache: cache} }

const flightColumns = `f.id, f.flight_number, a.name, f.origin, f.destination,
f.departure_time, f.arrival_time, f.total_seats, f.available_seats, f.price, f.status`
const flightSelectQuery = `SELECT ` + flightColumns + ` FROM flights f JOIN airlines a ON a.id=f.airline_id`

func readFlight(row pgx.Row) (*pb.Flight, error) {
	f := &pb.Flight{}
	var departure, arrival time.Time
	var state string
	err := row.Scan(&f.Id, &f.FlightNumber, &f.Airline, &f.Origin, &f.Destination,
		&departure, &arrival, &f.TotalSeats, &f.AvailableSeats, &f.Price, &state)
	if err != nil {
		return nil, err
	}
	f.DepartureTime, f.ArrivalTime = timestamppb.New(departure), timestamppb.New(arrival)
	f.Status = pb.FlightStatus(pb.FlightStatus_value[state])
	return f, nil
}

var iataCodePattern = regexp.MustCompile(`^[A-Z]{3}$`)

func (s *Server) SearchFlights(ctx context.Context, req *pb.SearchFlightsRequest) (*pb.SearchFlightsResponse, error) {
	if !validRoute(req.Origin, req.Destination) {
		return nil, status.Error(codes.InvalidArgument, "origin and destination must be different IATA codes")
	}
	query, args, date, err := buildSearchQuery(req)
	if err != nil {
		return nil, err
	}
	key := searchKey(req.Origin, req.Destination, date)
	result := &pb.SearchFlightsResponse{}
	hit, version := s.cache.readCached(ctx, key, result)
	if hit {
		return result, nil
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, databaseError(err)
	}
	defer rows.Close()
	for rows.Next() {
		flight, err := readFlight(rows)
		if err != nil {
			return nil, databaseError(err)
		}
		result.Flights = append(result.Flights, flight)
	}
	if rows.Err() != nil {
		return nil, databaseError(rows.Err())
	}
	s.cache.writeCached(ctx, key, version, result)
	return result, nil
}

func validRoute(origin, destination string) bool {
	return iataCodePattern.MatchString(origin) &&
		iataCodePattern.MatchString(destination) &&
		origin != destination
}

func buildSearchQuery(req *pb.SearchFlightsRequest) (string, []any, string, error) {
	query := flightSelectQuery + ` WHERE f.origin=$1 AND f.destination=$2 AND f.status='SCHEDULED'`
	args := []any{req.Origin, req.Destination}
	if req.Date == nil {
		return query + ` ORDER BY f.departure_time, f.id`, args, "any", nil
	}
	if req.Date.CheckValid() != nil || !req.Date.AsTime().Equal(req.Date.AsTime().Truncate(24*time.Hour)) {
		return "", nil, "", status.Error(codes.InvalidArgument, "date must be midnight UTC")
	}
	start := req.Date.AsTime()
	args = append(args, start, start.AddDate(0, 0, 1))
	query += ` AND f.departure_time >= $3 AND f.departure_time < $4`
	return query + ` ORDER BY f.departure_time, f.id`, args, start.Format(time.DateOnly), nil
}

func (s *Server) GetFlight(ctx context.Context, req *pb.GetFlightRequest) (*pb.Flight, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid flight_id")
	}
	flight := &pb.Flight{}
	key := "flight:" + strconv.FormatInt(req.Id, 10)
	hit, version := s.cache.readCached(ctx, key, flight)
	if hit {
		return flight, nil
	}
	flight, err := readFlight(s.db.QueryRow(ctx, flightSelectQuery+` WHERE f.id=$1`, req.Id))
	if err != nil {
		return nil, databaseError(err)
	}
	s.cache.writeCached(ctx, key, version, flight)
	return flight, nil
}

const reservationQuery = `SELECT id, flight_id, booking_id, seat_count, status FROM seat_reservations WHERE booking_id=$1`

func readReservation(row pgx.Row) (*pb.SeatReservation, error) {
	r := &pb.SeatReservation{}
	var state string
	err := row.Scan(&r.Id, &r.FlightId, &r.BookingId, &r.SeatCount, &state)
	r.Status = pb.ReservationStatus(pb.ReservationStatus_value[state])
	return r, err
}

func lockBookingID(ctx context.Context, tx pgx.Tx, id int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, id)
	return err
}

func (s *Server) ReserveSeats(ctx context.Context, req *pb.ReserveSeatsRequest) (*pb.SeatReservation, error) {
	if err := validateReservationRequest(req); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, databaseError(err)
	}
	defer tx.Rollback(context.Background())
	if err := lockBookingID(ctx, tx, req.BookingId); err != nil {
		return nil, databaseError(err)
	}
	existing, err := readReservation(tx.QueryRow(ctx, reservationQuery, req.BookingId))
	if err == nil {
		if err := validateExistingReservation(existing, req); err != nil {
			return nil, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, databaseError(err)
	}
	flight, err := lockFlight(ctx, tx, req.FlightId)
	if err != nil {
		return nil, databaseError(err)
	}
	if flight.Status != pb.FlightStatus_SCHEDULED {
		return nil, status.Error(codes.FailedPrecondition, "flight is not scheduled")
	}
	if flight.AvailableSeats < req.SeatCount {
		return nil, status.Error(codes.ResourceExhausted, "not enough seats")
	}
	reservation, err := createReservation(ctx, tx, req)
	if err != nil {
		return nil, databaseError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, databaseError(err)
	}
	s.cache.invalidateFlight(req.FlightId, flight.Origin, flight.Destination, flight.DepartureTime.AsTime())
	return reservation, nil
}

func validateExistingReservation(reservation *pb.SeatReservation, request *pb.ReserveSeatsRequest) error {
	if reservation.FlightId != request.FlightId || reservation.SeatCount != request.SeatCount {
		return status.Error(codes.AlreadyExists, "booking_id already used with different parameters")
	}
	if reservation.Status != pb.ReservationStatus_ACTIVE {
		return status.Error(codes.FailedPrecondition, "reservation is not active")
	}
	return nil
}

func lockFlight(ctx context.Context, tx pgx.Tx, flightID int64) (*pb.Flight, error) {
	return readFlight(tx.QueryRow(ctx, flightSelectQuery+` WHERE f.id=$1 FOR UPDATE OF f`, flightID))
}

func createReservation(ctx context.Context, tx pgx.Tx, request *pb.ReserveSeatsRequest) (*pb.SeatReservation, error) {
	reservation := &pb.SeatReservation{
		FlightId: request.FlightId, BookingId: request.BookingId,
		SeatCount: request.SeatCount, Status: pb.ReservationStatus_ACTIVE,
	}
	if _, err := tx.Exec(ctx, `UPDATE flights SET available_seats=available_seats-$1 WHERE id=$2`, request.SeatCount, request.FlightId); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `INSERT INTO seat_reservations (flight_id, booking_id, seat_count, status) VALUES ($1,$2,$3,'ACTIVE') RETURNING id`, request.FlightId, request.BookingId, request.SeatCount).Scan(&reservation.Id); err != nil {
		return nil, err
	}
	return reservation, nil
}

func validateReservationRequest(request *pb.ReserveSeatsRequest) error {
	if request.FlightId <= 0 {
		return status.Error(codes.InvalidArgument, "invalid flight_id")
	}
	if request.BookingId <= 0 || request.SeatCount <= 0 {
		return status.Error(codes.InvalidArgument, "invalid booking_id or seat_count")
	}
	return nil
}

func (s *Server) ReleaseReservation(ctx context.Context, req *pb.ReleaseReservationRequest) (*pb.ReleaseReservationResponse, error) {
	if req.BookingId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid booking_id")
	}
	bid := req.BookingId
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, databaseError(err)
	}
	defer tx.Rollback(context.Background())
	if err := lockBookingID(ctx, tx, bid); err != nil {
		return nil, databaseError(err)
	}
	reservation, err := readReservation(tx.QueryRow(ctx, reservationQuery+` FOR UPDATE`, bid))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, databaseError(err)
	}
	var flight *pb.Flight
	if err == nil && reservation.Status == pb.ReservationStatus_ACTIVE {
		flight, err = readFlight(tx.QueryRow(ctx, flightSelectQuery+` WHERE f.id=$1 FOR UPDATE OF f`, reservation.FlightId))
		if err != nil {
			return nil, databaseError(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE flights SET available_seats=available_seats+$1 WHERE id=$2`, reservation.SeatCount, reservation.FlightId); err != nil {
			return nil, databaseError(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE seat_reservations SET status='RELEASED' WHERE booking_id=$1`, bid); err != nil {
			return nil, databaseError(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, databaseError(err)
	}
	if flight != nil {
		s.cache.invalidateFlight(flight.Id, flight.Origin, flight.Destination, flight.DepartureTime.AsTime())
	}
	return &pb.ReleaseReservationResponse{}, nil
}

func databaseError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return status.Error(codes.NotFound, "flight not found")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	slog.Error("database error", "error", err)
	return status.Error(codes.Internal, "database operation failed")
}
