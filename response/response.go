// Package response defines the single JSON envelope shape every HTTP
// response in this API uses, so handlers and middleware never hand-roll
// their own success/error body shapes.
package response

import "github.com/gin-gonic/gin"

// SuccessResponse is the envelope for every successful response.
type SuccessResponse struct {
	Status string `json:"status"`
	Code   int    `json:"code"`
	Data   any    `json:"data"`
}

// ErrorResponse is the envelope for every error response. Msg must always
// be a client-safe, descriptive message — never a raw internal/backend
// error string.
type ErrorResponse struct {
	Status string `json:"status"`
	Code   int    `json:"code"`
	Msg    string `json:"msg"`
}

// SendSuccess writes a success envelope and sets the response status code.
func SendSuccess(c *gin.Context, data any, code int) {
	c.JSON(code, SuccessResponse{Status: "success", Code: code, Data: data})
}

// ThrowError writes an error envelope, sets the response status code, and
// aborts the Gin context so no further handlers in the chain run.
func ThrowError(c *gin.Context, message string, code int) {
	c.JSON(code, ErrorResponse{Status: "error", Code: code, Msg: message})
	c.Abort()
}
