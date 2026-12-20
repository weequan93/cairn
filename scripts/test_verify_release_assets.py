import hashlib
import io
import tarfile
import unittest
from unittest import mock

from verify_release_assets import verify_archive, verify_sidecar, verify_source_archive


def archive(entries, root="cairn-0.2.3-linux-amd64"):
    output = io.BytesIO()
    with tarfile.open(fileobj=output, mode="w:gz") as stream:
        for name, data, mode in entries:
            info = tarfile.TarInfo(root + "/" + name)
            info.size = len(data)
            info.mode = mode
            stream.addfile(info, io.BytesIO(data))
    return output.getvalue()


class ReleaseAssetVerifierTests(unittest.TestCase):
    def valid(self):
        return archive([
            ("cairn", b"binary", 0o755),
            ("README.md", b"readme", 0o644),
            ("build.txt", b"build", 0o644),
        ])

    def sidecar(self, payload, name="cairn-0.2.3-linux-amd64.tar.gz"):
        return f"{hashlib.sha256(payload).hexdigest()}  {name}\n".encode()

    def test_valid_archive(self):
        payload = self.valid()
        with mock.patch("verify_release_assets.subprocess.check_output", return_value="file: ELF 64-bit LSB pie executable, x86-64\n"):
            digest, entries = verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, self.sidecar(payload))
        self.assertEqual(digest, hashlib.sha256(payload).hexdigest())
        self.assertEqual(entries, 3)

    def test_bad_checksum_is_rejected(self):
        payload = self.valid()
        with self.assertRaisesRegex(ValueError, "checksum mismatch"):
            verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, b"0" * 64 + b"  cairn-0.2.3-linux-amd64.tar.gz\n")

    def test_architecture_mismatch_is_rejected(self):
        payload = self.valid()
        with mock.patch("verify_release_assets.subprocess.check_output", return_value="file: Mach-O 64-bit executable arm64\n"):
            with self.assertRaisesRegex(ValueError, "architecture mismatch"):
                verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, self.sidecar(payload))

    def test_path_traversal_is_rejected(self):
        payload = archive([
            ("cairn", b"binary", 0o755),
            ("README.md", b"readme", 0o644),
            ("build.txt", b"build", 0o644),
            ("../escape", b"bad", 0o644),
        ])
        with self.assertRaisesRegex(ValueError, "escapes root"):
            verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, self.sidecar(payload))

    def test_permissions_and_required_files_are_checked(self):
        payload = archive([
            ("cairn", b"binary", 0o644),
            ("README.md", b"readme", 0o644),
            ("build.txt", b"build", 0o644),
        ])
        with self.assertRaisesRegex(ValueError, "unexpected mode"):
            verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, self.sidecar(payload))
        payload = archive([("cairn", b"binary", 0o755), ("README.md", b"readme", 0o644)])
        with self.assertRaisesRegex(ValueError, "required files missing"):
            verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, self.sidecar(payload))

    def test_sensitive_files_are_rejected(self):
        for filename in (".env", ".aws/credentials", "data/admin.password", "certs/server.pem", "keys/service.key"):
            payload = archive([
                ("cairn", b"binary", 0o755),
                ("README.md", b"readme", 0o644),
                ("build.txt", b"build", 0o644),
                (filename, b"secret", 0o644),
            ])
            with self.subTest(filename=filename), self.assertRaisesRegex(ValueError, "sensitive archive entry"):
                verify_archive("cairn-0.2.3-linux-amd64.tar.gz", payload, self.sidecar(payload))

    def test_github_cli_is_required_for_api_mode(self):
        from verify_release_assets import github_assets
        with mock.patch("verify_release_assets.shutil.which", return_value=None):
            with self.assertRaisesRegex(ValueError, "GitHub CLI"):
                github_assets("weequan93/cairn")

    def test_source_sidecar_requires_download_filename(self):
        payload = b"source"
        good = f"{hashlib.sha256(payload).hexdigest()}  cairn-0.2.3-source.tar.gz\n".encode()
        self.assertEqual(verify_sidecar("cairn-0.2.3-source.tar.gz", payload, good), hashlib.sha256(payload).hexdigest())
        bad = good.replace(b"cairn-0.2.3-source.tar.gz", b"dist/cairn-0.2.3-source.tar.gz")
        with self.assertRaisesRegex(ValueError, "invalid checksum sidecar"):
            verify_sidecar("cairn-0.2.3-source.tar.gz", payload, bad)

    def test_source_archive_is_confined_to_root(self):
        payload = archive([("../escape", b"bad", 0o644)], root="cairn-0.2.3")
        sidecar = self.sidecar(payload, "cairn-0.2.3-source.tar.gz")
        with self.assertRaisesRegex(ValueError, "invalid source archive entry"):
            verify_source_archive("cairn-0.2.3-source.tar.gz", payload, sidecar)


if __name__ == "__main__":
    unittest.main()
