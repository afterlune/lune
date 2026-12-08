package model

import (
	"github.com/afterlune/luneCore/internal/modeltransport"
	publicmodel "github.com/afterlune/luneCore/model"
)

func ResponseFailure(err *ResponseError) *publicmodel.RequestError {
	return modeltransport.ResponseFailure(err)
}

func IsContextWindowError(err error) bool { return modeltransport.IsContextWindowError(err) }
