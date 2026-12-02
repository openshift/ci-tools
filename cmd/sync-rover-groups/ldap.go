package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"strings"

	ldapv3 "github.com/go-ldap/ldap/v3"
	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/ci-tools/pkg/rover"
)

type ldapGroupResolver struct {
	conn  ldapConn
	users []rover.User
}

type ldapConn interface {
	Search(searchRequest *ldapv3.SearchRequest) (*ldapv3.SearchResult, error)
}

type notFoundErr struct {
	group string
}

// IsNotFoundError returns true if the error indicates the provided
// object is not found.
func IsNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := err.(*notFoundErr)
	return ok
}

func (e *notFoundErr) Error() string {
	return fmt.Sprintf("failed to find group on the ldap server: %s", e.group)
}

func (r *ldapGroupResolver) resolve(name string) (*Group, error) {
	if r.conn == nil {
		return nil, fmt.Errorf("ldapGroupResolver's connection is nil")
	}

	filter := fmt.Sprintf("(&(objectClass=rhatRoverGroup)(cn=%s))", ldapv3.EscapeFilter(name))
	searchReq := ldapv3.NewSearchRequest("dc=redhat,dc=com", ldapv3.ScopeWholeSubtree, 0, 0, 0, false, filter, []string{"uniqueMember"}, []ldapv3.Control{})

	result, err := r.conn.Search(searchReq)
	if err != nil {
		return nil, fmt.Errorf("failed to search ldap: %w", err)
	}

	switch l := len(result.Entries); {
	case l == 0:
		return nil, &notFoundErr{group: name}
	case l > 1:
		// this should never happen
		return nil, fmt.Errorf("found %d group with the name: %s", l, name)
	}

	members := sets.New[string]()
	entry := result.Entries[0]
	for _, attribute := range entry.Attributes {
		for _, value := range attribute.Values {
			// the value starts with uid=<uid>,ou=users
			before, _, ok := strings.Cut(value, ",")
			if !ok {
				return nil, fmt.Errorf("the value does not contain ',': %s", value)
			}
			uidPart := before
			if !strings.HasPrefix(uidPart, "uid=") {
				return nil, fmt.Errorf("the value does not start with 'uid=': %s", value)
			}
			members.Insert(strings.TrimPrefix(uidPart, "uid="))
		}
	}
	return &Group{
		Name:    name,
		Members: sets.List(members),
	}, nil
}

func (r *ldapGroupResolver) collectGitHubUsers() ([]rover.User, error) {
	if r.conn == nil {
		return nil, fmt.Errorf("ldapGroupResolver's connection is nil")
	}

	if r.users != nil {
		return r.users, nil
	}

	searchReq := ldapv3.NewSearchRequest("ou=users,dc=redhat,dc=com", ldapv3.ScopeWholeSubtree, 0, 0, 0,
		false, "(rhatSocialURL=GitHub*)", []string{"uid", "rhatSocialURL", "rhatCostCenter"}, []ldapv3.Control{})

	result, err := r.conn.Search(searchReq)
	if err != nil {
		return nil, fmt.Errorf("failed to search ldap: %w", err)
	}

	if len(result.Entries) == 0 {
		logrus.Warn("found no users setting up github URL")
		return nil, nil
	}

	var ret []rover.User

	for _, entry := range result.Entries {
		kerberosID := entry.GetAttributeValue("uid")
		if kerberosID == "" {
			//should never happen
			return nil, fmt.Errorf("empty uid from LDAP server")
		}
		var gitHubID string
		for _, value := range entry.GetAttributeValues("rhatSocialURL") {
			if parsed := getGitHubID(value); parsed != "" {
				gitHubID = parsed
			}
		}
		if gitHubID == "" {
			logrus.WithField("kerberosID", kerberosID).WithField("entry", entry).Warn("failed to parse GitHub ID")
			continue
		}
		ret = append(ret, rover.User{UID: kerberosID, GitHubUsername: gitHubID, CostCenter: entry.GetAttributeValue("rhatCostCenter")})
	}

	return ret, nil
}

// getGitHubID returns the GitHub ID from the value
// which are the values of "rhatSocialURL" fields set up by Red Hatters at Rover.
// A user can have multiple "rhatSocialURL"s for GitHub, Twitter, LinkedIn etc, even multiple for GitHub.
// Example of such values: "Github->https://github.com/tom", "Github->https://github.com/tom/", or "Twitter->https://twitter.com/tom"
func getGitHubID(value string) string {
	if small := strings.ToLower(value); !strings.Contains(small, "github.com/") && !strings.Contains(small, "git.io/") {
		return ""
	}
	if strings.HasPrefix(value, "Github->") {
		slashSplit := strings.Split(value, "/")
		if ret := slashSplit[len(slashSplit)-1]; ret != "" {
			return ret
		} else if ret = slashSplit[len(slashSplit)-2]; ret != "" {
			return ret
		}
	}
	return ""
}

func ldapCredentials(bindDN, passwordFile string) (string, string, error) {
	dn := strings.TrimSpace(bindDN)
	if dn == "" {
		dn = strings.TrimSpace(os.Getenv("LDAP_BIND_DN"))
	}
	var password string
	if passwordFile != "" {
		raw, err := os.ReadFile(passwordFile)
		if err != nil {
			return "", "", fmt.Errorf("read ldap bind password file: %w", err)
		}
		password = strings.TrimSpace(string(raw))
	} else {
		password = os.Getenv("LDAP_BIND_PASSWORD")
	}
	return dn, password, nil
}

func dialLDAP(server, bindDN, password string) (*ldapv3.Conn, error) {
	conn, err := ldapv3.DialURL(fmt.Sprintf("ldap://%s", server))
	if err != nil {
		return nil, fmt.Errorf("dial ldap server %s: %w", server, err)
	}

	hostname := server
	if h, _, err := net.SplitHostPort(hostname); err == nil {
		hostname = h
	}
	tlsConfig := &tls.Config{
		ServerName:         hostname,
		InsecureSkipVerify: false,
	}
	if err := conn.StartTLS(tlsConfig); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to upgrade connection with starttls %s: %w", server, err)
	}
	if err := conn.Bind(bindDN, password); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ldap bind: %w", err)
	}
	return conn, nil
}
