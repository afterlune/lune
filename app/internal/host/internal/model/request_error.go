package model

import (
	"github.com/afterlune/lune/app/internal/host/model/transport"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

func ResponseFailure(err *ResponseError) *publicmodel.RequestError {
	return modeltransport.ResponseFailure(err)
}

func IsContextWindowError(err error) bool { return modeltransport.IsContextWindowError(err) }
