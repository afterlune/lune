package model

import (
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
)

func ResponseFailure(err *ResponseError) *publicmodel.RequestError {
	return modeltransport.ResponseFailure(err)
}

func IsContextWindowError(err error) bool { return modeltransport.IsContextWindowError(err) }
