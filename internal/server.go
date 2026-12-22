package internal

import (
	_ "ABIevm/docs"
	"ABIevm/internal/service/stakedao"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	echoSwagger "github.com/swaggo/echo-swagger"
)

type Server struct {
	e              *echo.Echo
	boldAutomation *stakedao.BOLDAutomation
}

func NewServer() *Server { return NewServerWithRegistry(nil) }

func NewServerWithRegistry(store stakedao.RegistryStore) *Server {
	s := &Server{
		e: echo.New(),
	}

	handler := NewHandlerWithRegistry(store)
	s.boldAutomation = handler.boldAutomation
	s.routes(handler)
	return s
}

func (s *Server) routes(api *Handler) {
	s.e.GET("/swagger/*", echoSwagger.WrapHandler)

	s.e.GET("/reservesAave/:network", api.HandleGetAaveReserves)

	s.e.GET("/reservesCurve/:network", api.HandleGetCurveReserves)

	s.e.GET("/reservesStakedao/:network", api.HandleGetStakeDaoReserves)
	s.e.GET("/reservesStakedao/:network/diagnostics", api.HandleGetStakeDaoDiagnostics)
	s.e.POST("/reservesStakedao/:network/calculations/prepare", api.HandlePrepareStakeDAOCalculation)
	s.e.POST("/reservesStakedao/:network/calculations/:calculationId/prices", api.HandleCalculateStakeDAOPrepared)
	s.e.GET("/reservesStakedao/:network/state", api.HandleGetStakeDaoState)
	s.e.GET("/reservesStakedao/:network/bold-campaigns", api.HandleGetStakeDaoBOLDCampaigns)
	s.e.GET("/reservesStakedao/:network/bold-campaigns/auto", api.HandleGetStakeDaoBOLDAutomation)
}

func (s *Server) Start() {
	if err := s.Run(context.Background()); err != nil {
		s.e.Logger.Fatal(err)
	}
}

// Run lets main close the Postgres pool after Echo finishes active requests.
func (s *Server) Run(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if s.boldAutomation != nil {
			s.boldAutomation.Run(workerCtx)
		}
	}()
	defer func() { stopWorker(); <-workerDone }()
	done := make(chan error, 1)
	go func() { done <- s.e.Start(":8081") }()
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := s.e.Shutdown(shutdownCtx)
		if err != nil {
			_ = s.e.Close()
		}
		<-done
		return err
	}
}
