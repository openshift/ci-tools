package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/config/secret"
	prowflagutil "sigs.k8s.io/prow/pkg/flagutil"
	"sigs.k8s.io/prow/pkg/github"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
	"github.com/openshift/ci-tools/pkg/github/orgclient"
	"github.com/openshift/ci-tools/pkg/promotion"
)

type githubClient interface {
	FindIssuesWithOrg(org, query, sort string, asc bool) ([]github.Issue, error)
	CreateIssue(org, repo, title, body string, milestone int, labels, assignees []string) (int, error)
	EditIssue(org, repo string, number int, issue *github.Issue) (*github.Issue, error)
	CloseIssue(org, repo string, number int) error
}

type options struct {
	promotion.FutureOptions
	github prowflagutil.GitHubOptions

	dryRun        bool
	excludedRepos prowflagutil.Strings
}

func (o *options) Validate() error {
	if err := o.FutureOptions.Validate(); err != nil {
		return err
	}
	if err := o.github.Validate(o.dryRun); err != nil {
		return err
	}
	return nil
}

// bind registers the merge blocker publisher's flags.
func (o *options) bind(fs *flag.FlagSet) {
	fs.BoolVar(&o.dryRun, "dry-run", true, "Dry run for testing. Uses API tokens but does not mutate.")
	fs.Var(&o.excludedRepos, "exclude-repo", "Skip issue management for this exact org/repo. Can be passed multiple times.")
	o.github.AddFlags(fs)
	o.FutureOptions.Bind(fs)
}

func gatherOptions() options {
	o := options{}
	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	o.bind(fs)
	if err := fs.Parse(os.Args[1:]); err != nil {
		logrus.WithError(err).Fatal("could not parse input")
	}
	return o
}

func main() {
	o := gatherOptions()
	if err := o.Validate(); err != nil {
		logrus.Fatalf("Invalid options: %v", err)
	}

	if o.github.TokenPath != "" {
		if err := secret.Add(o.github.TokenPath); err != nil {
			logrus.WithError(err).Fatal("Error starting secrets agent.")
		}
	}

	ghClient, err := o.github.GitHubClient(o.dryRun)
	if err != nil {
		logrus.WithError(err).Fatal("Error creating github client.")
	}

	client := &orgclient.OrgAwareClient{Client: ghClient, IsAppAuth: o.github.AppID != ""}
	botUser, err := client.BotUser()
	if err != nil {
		logrus.WithError(err).Fatal("Error getting bot's user.")
	}

	failed := false
	if err := ghClient.Throttle(300, 300); err != nil {
		logrus.WithError(err).Fatal("failed to throttle")
	}

	if err := o.OperateOnCIOperatorConfigDir(o.ConfigDir, api.WithoutOKD, func(_ *api.ReleaseBuildConfiguration, repoInfo *config.Info) error {
		if err := o.reconcileRepo(ghClient, botUser.Login, repoInfo, time.Sleep); err != nil {
			failed = true
		}
		return nil
	}); err != nil || failed {
		logrus.WithError(err).Fatal("Could not publish merge blocking issues.")
	}
}

// reconcileRepo skips excluded repositories and manages merge blockers for the rest.
// It pauses after contacting GitHub to respect the API's search rate limit.
func (o *options) reconcileRepo(client githubClient, githubLogin string, repoInfo *config.Info, pause func(time.Duration)) error {
	logger := config.LoggerForInfo(*repoInfo)
	if slices.Contains(o.excludedRepos.Strings(), repoInfo.Org+"/"+repoInfo.Repo) {
		logger.Info("Skipping merge blocker issue management due to --exclude-repo.")
		return nil
	}

	branches := sets.New[string]()
	for _, futureRelease := range o.FutureReleases.Strings() {
		futureBranch, err := promotion.DetermineReleaseBranch(o.CurrentRelease, futureRelease, repoInfo.Branch)
		if err != nil {
			logger.WithError(err).Error("Failed to determine release branch.")
			return err
		}
		if futureBranch == repoInfo.Branch {
			logger.Debugf("Skipping branch %s as it is the current development branch.", futureBranch)
			continue
		}
		branches.Insert(futureBranch)
	}

	err := manageIssues(client, githubLogin, repoInfo, branches, logger)
	pause(5 * time.Second)
	return err
}

func manageIssues(client githubClient, githubLogin string, repoInfo *config.Info, branches sets.Set[string], logger *logrus.Entry) error {
	var branchTokens []string
	var body strings.Builder
	body.WriteString(fmt.Sprintf("The following branches are being fast-forwarded from the current development branch (%s) as placeholders for future releases. No merging is allowed into these release branches until they are unfrozen for production release.\n\n", repoInfo.Branch))
	for _, branch := range sets.List(branches) {
		body.WriteString(fmt.Sprintf(" - `%s`\n", branch))
		branchTokens = append(branchTokens, fmt.Sprintf("branch:%s", branch))
	}
	body.WriteString("\nFor more information, see the [branching documentation](https://docs.ci.openshift.org/architecture/branching/).")
	title := fmt.Sprintf("Future Release Branches Frozen For Merging | %s", strings.Join(branchTokens, " "))

	query := fmt.Sprintf("is:issue state:open label:\"tide/merge-blocker\" repo:%s/%s author:%s", repoInfo.Org, repoInfo.Repo, githubLogin)
	sort := "updated"
	// We will make sure that the first issue in the list will be with the most recent update.
	ascending := false
	issues, err := client.FindIssuesWithOrg(repoInfo.Org, query, sort, ascending)
	if err != nil {
		logger.WithError(err).Error("Failed to search for open issues.")
		return err
	}
	closeIssues := func(issues []github.Issue, closingLog string) error {
		for _, issue := range issues {
			if err := client.CloseIssue(repoInfo.Org, repoInfo.Repo, issue.Number); err != nil {
				logger.WithError(err).Error("Failed to close issue.")
				return err
			}
			logger.WithField("number", issue.Number).Info(closingLog)
		}
		return nil
	}

	if len(branches) == 0 {
		if len(issues) > 0 {
			logger.Infof("Repository does not have any blocked branches, number of blocking issues to be deleted: %v", len(issues))
		}
		return closeIssues(issues, "Closed issue")
	}

	if len(issues) > 1 {
		logger.Warnf("Found more than one merge blocking issue by the bot: %v", len(issues))
		if err := closeIssues(issues[1:], "Closed extra issue"); err != nil {
			return err
		}
	}

	// we have an existing issue that needs to be up to date
	if len(issues) != 0 {
		logger = logger.WithField("merge-blocker", issues[0])
		existing := issues[0]
		needsUpdate := existing.Title != title || existing.Body != body.String()
		if !needsUpdate {
			logger.Info("Current merge-blocker issue is up to date, no update necessary.")
			return nil
		}

		toBeUpdated := existing
		toBeUpdated.Title = title
		toBeUpdated.Body = body.String()

		if _, err := client.EditIssue(repoInfo.Org, repoInfo.Repo, existing.Number, &toBeUpdated); err != nil {
			logger.WithError(err).Error("Failed to update issue.")
			return err
		}
		logger.WithField("number", toBeUpdated.Number).Info("Updated issue")
	} else {
		// we need to create a new issue
		issueNumber, err := client.CreateIssue(repoInfo.Org, repoInfo.Repo, title, body.String(), 0, []string{"tide/merge-blocker"}, []string{})
		if err != nil {
			logger.WithError(err).Error("Failed to create merge blocker issue.")
			return err
		}
		logger.WithField("number", issueNumber).Info("Created issue")
	}
	return nil
}
