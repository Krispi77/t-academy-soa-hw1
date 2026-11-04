package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	pb "flightbooking/api/flightv1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Server struct {
	db      *pgxpool.Pool
	flights pb.FlightServiceClient
}

type Booking struct {
	ID             int64     `json:"id"`
	UserID         string    `json:"user_id"`
	FlightID       int64     `json:"flight_id"`
	PassengerName  string    `json:"passenger_name"`
	PassengerEmail string    `json:"passenger_email"`
	SeatCount      int32     `json:"seat_count"`
	TotalPrice     int64     `json:"total_price"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
}

type createRequest struct {
	UserID         string `json:"user_id"`
	FlightID       int64  `json:"flight_id"`
	PassengerName  string `json:"passenger_name"`
	PassengerEmail string `json:"passenger_email"`
	SeatCount      int32  `json:"seat_count"`
}

var errTotalPriceOutOfRange = errors.New("total_price is out of range")

func NewServer(db *pgxpool.Pool, flights pb.FlightServiceClient) *Server {
	return &Server{db: db, flights: flights}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /flights", s.searchFlights)
	mux.HandleFunc("GET /flights/{id}", s.getFlight)
	mux.HandleFunc("POST /bookings", s.createBooking)
	mux.HandleFunc("GET /bookings/{id}", s.getBooking)
	mux.HandleFunc("GET /bookings", s.listBookings)
	mux.HandleFunc("POST /bookings/{id}/cancel", s.cancelBooking)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) searchFlights(w http.ResponseWriter, r *http.Request) {
	request, err := searchRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	flights, err := s.flights.SearchFlights(r.Context(), request)
	if err != nil {
		rpcError(w, err)
		return
	}
	writeProto(w, flights)
}

func (s *Server) getFlight(w http.ResponseWriter, r *http.Request) {
	flightID, err := positiveID(r.PathValue("id"), "flight_id")
	if err != nil {
		writeError(w, 400, "invalid flight_id")
		return
	}
	flight, err := s.flights.GetFlight(r.Context(), &pb.GetFlightRequest{Id: flightID})
	if err != nil {
		rpcError(w, err)
		return
	}
	writeProto(w, flight)
}

func (s *Server) createBooking(w http.ResponseWriter, r *http.Request) {
	request, err := decodeCreateRequest(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateCreateRequest(request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	booking, err := s.createConfirmedBooking(r.Context(), request)
	if err != nil {
		if isBookingInputError(err) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if isRPCError(err) {
			rpcError(w, err)
			return
		}
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, booking)
}

func searchRequest(r *http.Request) (*pb.SearchFlightsRequest, error) {
	query := r.URL.Query()
	request := &pb.SearchFlightsRequest{Origin: query.Get("origin"), Destination: query.Get("destination")}
	date := query.Get("date")
	if date == "" {
		return request, nil
	}
	value, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return nil, errors.New("date must be YYYY-MM-DD")
	}
	request.Date = timestamppb.New(value)
	return request, nil
}

func positiveID(value, name string) (int64, error) {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return id, nil
}

func decodeCreateRequest(w http.ResponseWriter, r *http.Request) (*createRequest, error) {
	var request createRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return nil, errors.New("invalid JSON body")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("expected one JSON object")
	}
	return &request, nil
}

func validateCreateRequest(request *createRequest) error {
	if request.FlightID <= 0 || strings.TrimSpace(request.UserID) == "" ||
		strings.TrimSpace(request.PassengerName) == "" || request.SeatCount <= 0 {
		return errors.New("user_id, flight_id, passenger_name and positive seat_count are required")
	}
	email, err := mail.ParseAddress(request.PassengerEmail)
	if err != nil || email.Address != request.PassengerEmail {
		return errors.New("invalid passenger_email")
	}
	return nil
}

func (s *Server) createConfirmedBooking(ctx context.Context, request *createRequest) (*Booking, error) {
	flight, err := s.flights.GetFlight(ctx, &pb.GetFlightRequest{Id: request.FlightID})
	if err != nil {
		return nil, err
	}
	if flight.Price <= 0 || flight.Price > math.MaxInt64/int64(request.SeatCount) {
		return nil, errTotalPriceOutOfRange
	}
	bookingID, err := s.nextBookingID(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.flights.ReserveSeats(ctx, &pb.ReserveSeatsRequest{
		FlightId: request.FlightID, BookingId: bookingID, SeatCount: request.SeatCount,
	}); err != nil {
		return nil, err
	}
	booking, err := s.insertBooking(ctx, bookingID, request, int64(request.SeatCount)*flight.Price)
	if err != nil {
		s.releaseReservation(bookingID)
		return nil, err
	}
	return booking, nil
}

func (s *Server) nextBookingID(ctx context.Context) (int64, error) {
	var bookingID int64
	err := s.db.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('bookings', 'id'))`).Scan(&bookingID)
	return bookingID, err
}

func (s *Server) insertBooking(ctx context.Context, bookingID int64, request *createRequest, totalPrice int64) (*Booking, error) {
	return scanBooking(s.db.QueryRow(ctx, `INSERT INTO bookings
		(id,user_id,flight_id,passenger_name,passenger_email,seat_count,total_price,status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'CONFIRMED') RETURNING `+bookingColumns,
		bookingID, request.UserID, request.FlightID, request.PassengerName,
		request.PassengerEmail, request.SeatCount, totalPrice))
}

func (s *Server) releaseReservation(bookingID int64) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := s.flights.ReleaseReservation(cleanupCtx, &pb.ReleaseReservationRequest{BookingId: bookingID}); err != nil {
		slog.Error("reservation release failed", "booking_id", bookingID, "error", err)
	}
}

func isBookingInputError(err error) bool {
	return errors.Is(err, errTotalPriceOutOfRange)
}

func isRPCError(err error) bool {
	code := status.Code(err)
	return code != codes.Unknown && code != codes.OK
}

const bookingColumns = `id,user_id,flight_id,passenger_name,passenger_email,seat_count,total_price,status,created_at`

func scanBooking(row pgx.Row) (*Booking, error) {
	b := &Booking{}
	err := row.Scan(&b.ID, &b.UserID, &b.FlightID, &b.PassengerName, &b.PassengerEmail, &b.SeatCount, &b.TotalPrice, &b.Status, &b.CreatedAt)
	return b, err
}

func (s *Server) getBooking(w http.ResponseWriter, r *http.Request) {
	bookingID, err := positiveID(r.PathValue("id"), "booking_id")
	if err != nil {
		writeError(w, 400, "invalid booking_id")
		return
	}
	booking, err := s.findBooking(r.Context(), bookingID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "booking not found")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, 200, booking)
}

func (s *Server) listBookings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("user_id")
	if strings.TrimSpace(userID) == "" {
		writeError(w, 400, "user_id is required")
		return
	}
	bookings, err := s.findBookings(r.Context(), userID)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, 200, bookings)
}

func (s *Server) cancelBooking(w http.ResponseWriter, r *http.Request) {
	bookingID, err := positiveID(r.PathValue("id"), "booking_id")
	if err != nil {
		writeError(w, 400, "invalid booking_id")
		return
	}
	booking, err := s.cancelConfirmedBooking(r.Context(), bookingID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "booking not found")
		return
	}
	if err != nil {
		if isRPCError(err) {
			rpcError(w, err)
			return
		}
		internalError(w, err)
		return
	}
	writeJSON(w, 200, booking)
}

func (s *Server) findBooking(ctx context.Context, bookingID int64) (*Booking, error) {
	return scanBooking(s.db.QueryRow(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE id=$1`, bookingID))
}

func (s *Server) findBookings(ctx context.Context, userID string) ([]*Booking, error) {
	rows, err := s.db.Query(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE user_id=$1 ORDER BY created_at,id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bookings := make([]*Booking, 0)
	for rows.Next() {
		booking, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		bookings = append(bookings, booking)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return bookings, nil
}

func (s *Server) cancelConfirmedBooking(ctx context.Context, bookingID int64) (*Booking, error) {
	transaction, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer transaction.Rollback(context.Background())

	booking, err := scanBooking(transaction.QueryRow(ctx,
		`SELECT `+bookingColumns+` FROM bookings WHERE id=$1 FOR UPDATE`, bookingID))
	if err != nil {
		return nil, err
	}
	if booking.Status == "CANCELLED" {
		return booking, nil
	}
	if _, err := s.flights.ReleaseReservation(ctx, &pb.ReleaseReservationRequest{BookingId: bookingID}); err != nil {
		return nil, err
	}
	booking, err = scanBooking(transaction.QueryRow(ctx,
		`UPDATE bookings SET status='CANCELLED' WHERE id=$1 RETURNING `+bookingColumns, bookingID))
	if err != nil {
		return nil, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, err
	}
	return booking, nil
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Warn("write response", "error", err)
	}
}

func writeProto(w http.ResponseWriter, message proto.Message) {
	data, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(message)
	if err != nil {
		internalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

func internalError(w http.ResponseWriter, err error) {
	slog.Error("booking operation failed", "error", err)
	writeError(w, 500, "internal server error")
}

func rpcError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		err = status.FromContextError(err).Err()
	}
	code := 500
	switch status.Code(err) {
	case codes.InvalidArgument:
		code = 400
	case codes.NotFound:
		code = 404
	case codes.AlreadyExists, codes.FailedPrecondition, codes.ResourceExhausted:
		code = 409
	case codes.Unauthenticated:
		code = 401
	case codes.PermissionDenied:
		code = 403
	case codes.Unavailable:
		code = 503
	case codes.DeadlineExceeded:
		code = 504
	case codes.Canceled:
		code = 408
	}
	if code == 500 {
		internalError(w, err)
		return
	}
	writeError(w, code, status.Convert(err).Message())
}
