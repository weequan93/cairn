import unittest

from pre_signup import USE_PROVIDER, handler


def user(name, status="CONFIRMED", verified="true", enabled=True, created="2026-01-01"):
    return {"Username": name, "UserStatus": status, "Enabled": enabled, "UserCreateDate": created,
            "Attributes": [{"Name": "email", "Value": "sam@example.test"},
                           {"Name": "email_verified", "Value": verified}]}


class Pool:
    def __init__(self, *pages, fail=False):
        self.pages, self.fail, self.links, self.filters = list(pages) or [[]], fail, [], []

    def list_users(self, UserPoolId, Filter, PaginationToken=None):
        self.filters.append(Filter)
        at = int(PaginationToken or 0)
        reply = {"Users": self.pages[at]}
        if at + 1 < len(self.pages):
            reply["PaginationToken"] = str(at + 1)
        return reply

    def admin_link_provider_for_user(self, **request):
        if self.fail:
            raise RuntimeError("throttled")
        self.links.append(request)


def event(source="PreSignUp_ExternalProvider", name="google_123", email="sam@example.test", verified="true"):
    return {"triggerSource": source, "userPoolId": "pool", "userName": name, "response": {},
            "request": {"userAttributes": {"email": email, "email_verified": verified}}}


def run(pool, **kwargs):
    return handler(event(**kwargs), client=pool)


class Linking(unittest.TestCase):
    def test_google_joins_the_email_account(self):
        pool = Pool([user("sam")])
        result = run(pool)
        self.assertEqual(pool.links, [{"UserPoolId": "pool",
                                       "DestinationUser": {"ProviderName": "Cognito", "ProviderAttributeValue": "sam"},
                                       "SourceUser": {"ProviderName": "Google", "ProviderAttributeName": "Cognito_Subject",
                                                      "ProviderAttributeValue": "123"}}])
        self.assertEqual(result["response"], {}, "the trigger must not confirm or verify anything")

    def test_apple_joins_the_google_account(self):
        pool = Pool([user("Google_123", "EXTERNAL_PROVIDER")])
        run(pool, name="signinwithapple_000.abc.1")
        self.assertEqual(pool.links[0]["DestinationUser"], {"ProviderName": "Google", "ProviderAttributeValue": "123"})
        self.assertEqual(pool.links[0]["SourceUser"]["ProviderName"], "SignInWithApple")

    def test_email_account_is_preferred_and_pages_are_read(self):
        pool = Pool([user("Google_123", "EXTERNAL_PROVIDER", created="2025-01-01")], [user("sam")])
        run(pool, name="SignInWithApple_9")
        self.assertEqual(pool.links[0]["DestinationUser"]["ProviderAttributeValue"], "sam")

    def test_nothing_unproven_is_linked(self):
        for name, existing in {"unconfirmed": user("sam", "UNCONFIRMED"), "unverified": user("sam", verified="false"),
                               "disabled": user("sam", enabled=False)}.items():
            pool = Pool([existing])
            run(pool)
            self.assertEqual(pool.links, [], name)
        for kwargs in ({"verified": "false"}, {"verified": ""}, {"name": "othersaml_1"},
                       {"email": ""}, {"email": 'a"b@example.test'}):
            pool = Pool([user("sam")])
            run(pool, **kwargs)
            self.assertEqual(pool.links, [], kwargs)

    def test_first_sign_in_and_admin_creation_pass_through(self):
        for pool, kwargs in ((Pool(), {}), (Pool([user("sam")]), {"source": "PreSignUp_AdminCreateUser"})):
            run(pool, **kwargs)
            self.assertEqual(pool.links, [])

    def test_a_failed_link_stops_the_sign_in(self):
        with self.assertRaises(RuntimeError):
            run(Pool([user("sam")], fail=True))

    def test_email_sign_up_is_sent_to_the_existing_button(self):
        with self.assertRaisesRegex(Exception, USE_PROVIDER):
            run(Pool([user("Google_123", "EXTERNAL_PROVIDER")]), source="PreSignUp_SignUp", name="sam")
        for existing in (user("Google_1", "EXTERNAL_PROVIDER", verified="false"), user("other")):
            run(Pool([existing]), source="PreSignUp_SignUp", name="sam")


if __name__ == "__main__":
    unittest.main()
