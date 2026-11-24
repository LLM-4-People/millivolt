#!/usr/bin/env python3
"""Pin the capture gallery to one registry, one manifest and one page.

The registry is the schema: every plate it declares must have a committed
capture, a line in the generated page, a working plate upgrade and a route.
The manifest is the evidence: the bytes, dimensions and dashboard digest of
the run. The page is generated, so a hand edit is drift, not content.
"""
from __future__ import annotations

import tempfile
import unittest
from dataclasses import replace
from html import escape
from pathlib import Path
from unittest.mock import patch

from scripts import site_plates
from scripts.gallery import GALLERY, manifest, model
from scripts.gallery import render
from tests.support import ROOT


class CaptureGalleryTests(unittest.TestCase):
    def test_manifest_matches_the_registry_and_current_ui(self):
        errors = manifest.verify(GALLERY)
        self.assertEqual(errors, [], "\n".join(errors))

    def test_gallery_page_is_generated_from_the_registry(self):
        self.assertEqual(render.check(), [])

    def test_every_plate_is_published_and_captioned(self):
        page = (ROOT / "docs/gallery.md").read_text(encoding="utf-8")
        for plate in GALLERY.plates:
            self.assertEqual(page.count(plate.path), 1,
                             f"{plate.path} must appear exactly once in the gallery")
            self.assertIn(escape(plate.alt, quote=True), page)
            self.assertIn(escape(plate.title), page)
            self.assertIn(escape(plate.note), page)
        self.assertEqual(page.count("<figure>"), len(GALLERY.plates))
        self.assertEqual(page.count("<figcaption>"), len(GALLERY.plates))

    def test_plate_numbers_follow_registry_order(self):
        numbers = [GALLERY.number(plate) for plate in GALLERY.plates]
        self.assertEqual(len(numbers), 40)
        self.assertEqual(numbers, list(range(1, len(GALLERY.plates) + 1)))

    def test_plugin_station_declares_three_scenes_and_routes(self):
        plates = [plate for plate in GALLERY.plates if plate.station == "plugins"]
        self.assertEqual([plate.id for plate in plates], [
            "plugins-overview", "plugins-mobile", "plugins-staged"])
        self.assertTrue(all(plate.kind == "plugins" for plate in plates))
        self.assertEqual([site_plates.route(plate) for plate in plates], [
            "view · plugins", "view · plugins", "view · plugins · staged"])
        self.assertIs(plates[2].setup.get("staged"), True)

    def test_plugin_staged_setup_rejects_a_non_boolean(self):
        plate = GALLERY.plate("plugins-staged")
        invalid = replace(plate, setup={**plate.setup, "staged": "yes"})
        stations = tuple(station for station in GALLERY.stations if station.id == "plugins")
        with self.assertRaisesRegex(ValueError, "staged must be a boolean"):
            model.load(stations, (invalid,))

    def test_capture_configuration_is_generated_from_the_public_example(self):
        from scripts.gallery import capture_config

        self.assertEqual(capture_config.check(), [])
        self.assertEqual(capture_config.CAPTURE.read_bytes(), capture_config.render())
        source = capture_config.EXAMPLE.read_text(encoding="utf-8").splitlines()
        generated = capture_config.CAPTURE.read_text(encoding="utf-8").splitlines()
        self.assertEqual(len(generated), len(source) + 1)
        changed = [(before, after) for before, after in zip(source, generated[1:]) if before != after]
        self.assertEqual([before.split(":", 1)[0] for before, _ in changed],
                         list(capture_config.OVERLAYS))

    def test_capture_configuration_check_rejects_missing_and_stale_bytes(self):
        from scripts.gallery import capture_config

        with tempfile.TemporaryDirectory(prefix="millivolt-gallery-config-") as temporary:
            target = Path(temporary) / "capture.yaml"
            with patch.object(capture_config, "CAPTURE", target):
                self.assertTrue(any("missing" in error for error in capture_config.check()))
                with self.assertRaisesRegex(ValueError, "missing"):
                    capture_config.admitted_documents()
                expected = capture_config.render()
                target.write_bytes(expected.replace(b"plugins_enabled: true", b"plugins_enabled: false"))
                self.assertTrue(any("differs" in error for error in capture_config.check()))
                with self.assertRaisesRegex(ValueError, "differs"):
                    capture_config.admitted_documents()

    def test_every_route_is_named(self):
        for plate in GALLERY.plates:
            self.assertTrue(site_plates.route(plate).strip(), plate.id)

    def test_plain_markdown_image_becomes_a_plate(self):
        plate = GALLERY.plates[0]
        content = (
            '<p><img src="../assets/images/'
            + plate.path.removeprefix("images/")
            + '" alt="capture" width="1920" height="1200" loading="lazy" decoding="async"></p>')
        rendered = site_plates.enhance(content)
        self.assertIn('class="doc-plate"', rendered)
        self.assertIn('class="plate-hd"', rendered)
        self.assertIn("split · black / clear", rendered)
        self.assertIn('class="plate-link"', rendered)
        self.assertIn(escape(plate.note), rendered)
        self.assertEqual(rendered.count("<figure"), 1)
        self.assertNotIn("<p><img", rendered)

    def test_generated_figure_keeps_one_plate_and_drops_the_redundant_caption(self):
        plate = GALLERY.plates[0]
        content = (
            "<figure>\n<img src=\"images/"
            + plate.path.removeprefix("images/")
            + '" alt="capture">\n'
            "<figcaption><strong>01 · " + escape(plate.title) + "</strong> "
            + escape(plate.note) + "</figcaption>\n</figure>")
        rendered = site_plates.enhance(content)
        self.assertEqual(rendered.count("<figure"), 1)
        self.assertEqual(rendered.count("<figcaption"), 1)
        self.assertNotIn("<strong>01", rendered)
        self.assertIn(escape(plate.note), rendered)

    def test_unknown_art_is_left_alone(self):
        original = '<p><img src="assets/images/diagrams/reverse-proxy.svg" alt="topology" width="1200" height="420"></p>'
        self.assertEqual(site_plates.enhance(original), original)


if __name__ == "__main__":
    unittest.main()
