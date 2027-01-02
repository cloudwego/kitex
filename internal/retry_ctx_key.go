package internal

// RetryCtxKey identifies the per-RPC retry request state stored in the client context.
type RetryCtxKey string

// CtxReqOp is used to ignore RPC Request concurrent write.
const CtxReqOp RetryCtxKey = "K_REQ_OP"
