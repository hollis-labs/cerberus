package supervise

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/hollis-labs/cerberus/internal/config"
	localconn "github.com/hollis-labs/cerberus/internal/connector/local"
	"github.com/hollis-labs/cerberus/internal/routes"
)

func (s *Service) withRoutes(ctx context.Context, cfg *config.ConfigV2, req Request, action func() *OpResult) *OpResult {
	res, _, err := requireLocalProcess(cfg, req.ID)
	if err != nil {
		return failed(req.ID, err)
	}
	if err = s.refuseSelf(res); err != nil {
		return failed(req.ID, err)
	}
	if cfg.Routes == nil {
		if res.Route != nil {
			return failed(req.ID, errors.New("resource declares a route but operator routes configuration is missing"))
		}
		return action()
	}
	var out *OpResult
	manager := routes.Manager{Current: func() error {
		current, currentErr := s.config()
		if currentErr != nil {
			return currentErr
		}
		if !reflect.DeepEqual(current.Routes, cfg.Routes) || !reflect.DeepEqual(current.Resources, cfg.Resources) {
			return errors.New("route configuration changed during operation; retry")
		}
		return nil
	}}
	err = manager.Reconcile(ctx, *cfg.Routes, cfg.Resources, req.ID, req.Verb == localconn.OpRemove, func() error {
		out = action()
		if !out.Success {
			return fmt.Errorf("workload operation failed: %s", out.Error)
		}
		return nil
	})
	if err != nil {
		return failed(req.ID, err)
	}
	return out
}
