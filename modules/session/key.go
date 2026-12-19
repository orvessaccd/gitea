// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package session

const (
	KeyUID = "uid"

	KeyImpersonatorData = "impersonatorData"

	KeyUserHasTwoFactorAuth = "userHasTwoFactorAuth"
	// Enrollment alone does not identify the source or factors used for this sign-in.
	KeySignInSourceID        = "signInSourceID"
	KeyPendingSignInSourceID = "pendingSignInSourceID"
	KeySignInUnix            = "signInUnix"
	KeySecondFactorVerified  = "secondFactorVerified"

	// KeySignInMethod records how the current session was authenticated so logout
	// can decide whether RP-initiated OIDC logout is appropriate.
	KeySignInMethod = "signInMethod"

	SignInMethodOAuth2 = "oauth2"
)
