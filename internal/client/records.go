package client

import (
	"google.golang.org/protobuf/proto"

	runnerv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/runner/v1"
)

// RecordOf unpacks the service's typed message in job (runnerv1.Job.record) as an M. It returns false for a job without a record or with a
// record of another type.
func RecordOf[M any, P interface {
	*M
	proto.Message
}](job *runnerv1.Job) (P, bool) {
	record := P(new(M))
	if err := job.GetRecord().UnmarshalTo(record); err != nil {
		return nil, false
	}
	return record, true
}
