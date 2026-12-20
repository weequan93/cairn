import hashlib
import json
from pathlib import Path
import tarfile
import tempfile
import unittest

from platform_preflight import inspect_archive, preflight


class PlatformPreflightTests(unittest.TestCase):
    def make_archive(self, *, bad_checksum=False, unsafe=False):
        directory = Path(tempfile.mkdtemp())
        archive = directory / "cairn-0.2.3-linux-arm64.tar.gz"
        root = "cairn-0.2.3-linux-arm64"
        with tarfile.open(archive, "w:gz") as output:
            for name, data, mode in ((f"{root}/cairn", b"binary", 0o755),
                                     (f"{root}/README.md", b"readme", 0o644)):
                info = tarfile.TarInfo("../escape" if unsafe else name)
                info.size, info.mode = len(data), mode
                output.addfile(info, __import__("io").BytesIO(data))
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        (archive.with_name(archive.name + ".sha256")).write_text(
            ("0" * 64 if bad_checksum else digest) + "  " + archive.name + "\n")
        return archive

    def test_valid_archive(self):
        result = inspect_archive(self.make_archive())
        self.assertEqual(result["entries"], 2)
        self.assertTrue(result["binary_type"])

    def test_checksum_is_required(self):
        with self.assertRaisesRegex(ValueError, "checksum mismatch"):
            inspect_archive(self.make_archive(bad_checksum=True))

    def test_paths_are_confined(self):
        with self.assertRaisesRegex(ValueError, "unexpected path"):
            inspect_archive(self.make_archive(unsafe=True))

    def test_required_platform_rejects_mismatch(self):
        with self.assertRaisesRegex(ValueError, "does not match"):
            preflight(self.make_archive(), Path("."), "linux-amd64")


if __name__ == "__main__":
    unittest.main()
