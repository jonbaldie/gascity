package api

import (
	"context"
	"errors"

	"github.com/gastownhall/gascity/internal/cityinit"
)

func (f *fakeInitializer) Init(context.Context, cityinit.InitRequest) (*cityinit.InitResult, error) {
	return nil, errors.New("Init should not be called by supervisor tests")
}

func (f *fakeInitializer) Scaffold(_ context.Context, req cityinit.InitRequest) (*cityinit.InitResult, error) {
	f.scaffoldReq = req
	if f.scaffoldErr != nil {
		return nil, f.scaffoldErr
	}
	return f.scaffoldResult, nil
}

func (f *fakeInitializer) Unregister(_ context.Context, req cityinit.UnregisterRequest) (*cityinit.UnregisterResult, error) {
	f.unregisterReq = req
	if f.unregisterErr != nil {
		return nil, f.unregisterErr
	}
	return f.unregisterResult, nil
}
