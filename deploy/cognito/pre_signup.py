"""Cognito pre sign-up trigger: one person, one account, per verified email.

Cairn keys memberships by the token's subject, so signing in with Google and
later with Apple or an emailed code must land on the same user pool user.
Linking lets the new identity sign in as the existing one, so it happens only
when both sides have a verified address.
"""

# userName of a federated user is "<provider>_<id>"; the API wants these names.
PROVIDERS = {"google": "Google", "signinwithapple": "SignInWithApple"}

# Cairn looks for this in the error Cognito sends back to the console.
USE_PROVIDER = "CAIRN_USE_PROVIDER"


def handler(event, context=None, client=None):
    source = event.get("triggerSource")
    if source not in ("PreSignUp_ExternalProvider", "PreSignUp_SignUp"):
        return event  # accounts an administrator creates are left alone
    attributes = event["request"]["userAttributes"]
    email = attributes.get("email", "")
    # The address goes into a quoted search filter.
    if not email or '"' in email or "\\" in email:
        return event
    if client is None:
        import boto3  # provided by the Lambda runtime

        client = boto3.client("cognito-idp")
    pool = event["userPoolId"]
    existing = owners(client, pool, email, event.get("userName", ""))

    if source == "PreSignUp_SignUp":
        # An email account cannot be merged into a Google or Apple one later,
        # so send the person back to the button they used the first time.
        if any(user["UserStatus"] == "EXTERNAL_PROVIDER" for user in existing):
            raise Exception(USE_PROVIDER)
        return event

    prefix, _, subject = event.get("userName", "").partition("_")
    provider = PROVIDERS.get(prefix.lower())
    if not provider or not subject or attributes.get("email_verified") not in ("true", True):
        return event
    if not existing:
        return event
    # A failure here stops the sign-in, which is better than a second account.
    client.admin_link_provider_for_user(
        UserPoolId=pool,
        DestinationUser=destination(existing[0]),
        SourceUser={"ProviderName": provider, "ProviderAttributeName": "Cognito_Subject",
                    "ProviderAttributeValue": subject},
    )
    return event


def owners(client, pool, email, new_name):
    """Enabled users who have proven they own the address, email accounts first."""
    found, page = [], {}
    while True:
        reply = client.list_users(UserPoolId=pool, Filter=f'email = "{email}"', **page)
        for user in reply.get("Users", []):
            values = {a["Name"]: a["Value"] for a in user.get("Attributes", [])}
            # Anyone can start a sign-up with someone else's address; until it is
            # confirmed it says nothing about who owns it.
            if (user.get("Enabled") and user.get("UserStatus") in ("CONFIRMED", "EXTERNAL_PROVIDER")
                    and values.get("email_verified") == "true" and user["Username"] != new_name):
                found.append(user)
        if not reply.get("PaginationToken"):
            break
        page = {"PaginationToken": reply["PaginationToken"]}
    return sorted(found, key=lambda u: (u["UserStatus"] != "CONFIRMED", str(u.get("UserCreateDate", "")), u["Username"]))


def destination(user):
    """A local user is named by username, a federated one by its provider's id."""
    if user["UserStatus"] == "EXTERNAL_PROVIDER":
        prefix, _, subject = user["Username"].partition("_")
        provider = PROVIDERS.get(prefix.lower())
        if provider and subject:
            return {"ProviderName": provider, "ProviderAttributeValue": subject}
    return {"ProviderName": "Cognito", "ProviderAttributeValue": user["Username"]}
