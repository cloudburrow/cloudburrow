package dataproc

import (
	"errors"

	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
)

// sparkFailure is the message a workload or cluster that Spark could not
// run for err fails with, and the code of its operation's error.
//
// The refusal of `up --offline` to fetch what its cache lacks (#2759) is
// a missing prerequisite the client should not retry until it is fixed
// (prefetch the version, copy the state directory): FAILED_PRECONDITION,
// as google.rpc.Code has it ("the system is not in a state required for
// the operation's execution … the client should not retry until the
// system state has been explicitly fixed"), and as Dataproc answers a job
// submitted to a cluster whose master runs no agent (#2913). Its message
// is the refusal alone, which names what is missing and how to prefetch
// it. Any other failure stays UNKNOWN, as before.
func sparkFailure(err error) (string, codes.Code) {
	if msg, ok := sparkproc.OfflineRefusal(err); ok {
		return msg, codes.FailedPrecondition
	}
	var u *sparkproc.Unavailable
	if errors.As(err, &u) {
		return "Apache Spark is not available on this instance: " + u.Msg, codes.Unknown
	}
	return err.Error(), codes.Unknown
}
