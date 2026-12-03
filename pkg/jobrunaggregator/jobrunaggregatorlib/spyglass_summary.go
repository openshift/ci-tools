package jobrunaggregatorlib

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/openshift/ci-tools/pkg/jobrunaggregator/jobrunaggregatorapi"
)

func htmlForJobRuns(ctx context.Context, finishedJobsToAggregate, unfinishedJobsToAggregate []jobrunaggregatorapi.JobRunInfo, jobSummaryInfo string) string {
	var html strings.Builder
	html.WriteString(fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
<title>
job-run-summary for %s
</title>
<style>
a {
	color: #ff8caa;
}
a:visited {
	color: #ff8caa;
}
a:hover {
	color: #ffffff;
}
body {
	background-color: rgba(0,0,0,.54);
	color: #ffffff;
}
</style>
</head>
<body>`, jobSummaryInfo))

	if len(unfinishedJobsToAggregate) > 0 {
		html.WriteString(fmt.Sprintf(`
<h2>Unfinished Jobs %s</h2>
<ol>
`, jobSummaryInfo))
		for _, job := range unfinishedJobsToAggregate {
			html.WriteString(`<li>`)
			html.WriteString(fmt.Sprintf(`<a target="_blank" href="%s">%s/%s</a>`, job.GetHumanURL(), job.GetJobName(), job.GetJobRunID()))
			prowJob, err := job.GetProwJob(ctx)
			if err != nil {
				html.WriteString(fmt.Sprintf(" unable to get prowjob: %v\n", err))
			}
			if prowJob != nil {
				html.WriteString(fmt.Sprintf("%v did not finish since %v\n", prowJob.Spec.Cluster, prowJob.CreationTimestamp))
			}
			html.WriteString("</li>\n")
		}
		html.WriteString(`
</ol>
<br/>
`)
	}

	if len(finishedJobsToAggregate) > 0 {
		html.WriteString(fmt.Sprintf(`
<h2>Finished Jobs %s</h2>
<ol>
`, jobSummaryInfo))
		for _, job := range finishedJobsToAggregate {
			html.WriteString(`<li>`)
			html.WriteString(fmt.Sprintf(`<a target="_blank" href="%s">%s/%s</a>`, job.GetHumanURL(), job.GetJobName(), job.GetJobRunID()))
			prowJob, err := job.GetProwJob(ctx)
			if err != nil {
				html.WriteString(fmt.Sprintf(" unable to get prowjob: %v\n", err))
			}
			if prowJob != nil {
				duration := 0 * time.Second
				if prowJob.Status.CompletionTime != nil {
					duration = prowJob.Status.CompletionTime.Sub(prowJob.Status.StartTime.Time)
				}
				// Create a string of asterisks proportional to the number of seconds (scaled down by 1000)
				// so we can visually ascertain relative job time.
				scaleSeconds := int(duration.Seconds() / 1000.0)
				stars := strings.Repeat("*", scaleSeconds)
				html.WriteString(fmt.Sprintf(" %v %v after %v %v\n", prowJob.Spec.Cluster, prowJob.Status.State, duration, stars))
			}
			html.WriteString("</li>\n")
		}
		html.WriteString(`
</ol>
<br/>
`)
	}

	html.WriteString(`
</body>
</html>`)

	return html.String()
}
