package model

import (
	"github.com/afterlune/lune/core/internal/modeltransport"
	publicmodel "github.com/afterlune/lune/core/model"
)

func ResponseFailure(err *ResponseError) *publicmodel.RequestError {
	return modeltransport.ResponseFailure(err)
}

func IsContextWindowError(err error) bool { return modeltransport.IsContextWindowError(err) }
