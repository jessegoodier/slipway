package main

import (
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
)

// userCreds hands out credentials for the invoker role, assumed once per user with their atespace (<team>-u-<id>) as the
// session name and the user-id session tag. CUR 2.0 then attributes each Bedrock call to the user
// (line_item_iam_principal and the iamPrincipal/user-id cost allocation tag), also when several teams share an AWS
// account. The id, never the email, goes to AWS billing.
type userCreds struct {
	sts  stscreds.AssumeRoleAPIClient
	role string
	mu   sync.Mutex
	// One cache per user seen; add LRU eviction if scaling past thousands of active users.
	byUser map[string]*aws.CredentialsCache
}

func newUserCreds(client stscreds.AssumeRoleAPIClient, role string) *userCreds {
	return &userCreds{sts: client, role: role, byUser: map[string]*aws.CredentialsCache{}}
}

func (u *userCreds) For(user string) aws.CredentialsProvider {
	u.mu.Lock()
	defer u.mu.Unlock()
	c, ok := u.byUser[user]
	if !ok {
		c = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(u.sts, u.role, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = user // a DNS label: at most 63 of the 64 characters, all valid
			o.Tags = []types.Tag{{Key: aws.String("user-id"), Value: aws.String(user)}}
			o.Duration = time.Hour // the maximum for a role chained from Pod Identity
		}))
		u.byUser[user] = c
	}
	return c
}
