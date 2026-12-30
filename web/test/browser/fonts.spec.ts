import { expect, test } from "@playwright/test";

const samples = [
  { family: "Inter Variable", glyphs: "ĢĶĻŅ" },
  { family: "JetBrains Mono Variable", glyphs: "ỵḍ" },
];
const weights = [400, 500, 550, 600, 650, 700];

for (const { family, glyphs } of samples) {
  for (const weight of weights) {
    test(`${family} at weight ${weight} keeps precomposed accents within the letter`, async ({
      page,
    }) => {
      await page.goto("/");

      const result = await page.evaluate(
        async ({ family, glyphs, weight }) => {
          const font = `${weight} 64px "${family}"`;
          const faces = await document.fonts.load(font, `k${glyphs}`);
          const context = document.createElement("canvas").getContext("2d")!;
          context.font = font;

          const detachedAccents = [...glyphs].filter((glyph) => {
            // The regression puts the mark after the letter when it follows another glyph.
            const { width, actualBoundingBoxRight } = context.measureText(`k${glyph}`);
            // Allow ordinary glyph overhang at this size.
            return actualBoundingBoxRight - width > 5;
          });

          return { loadedFaces: faces.length, detachedAccents };
        },
        { family, glyphs, weight },
      );

      expect(result.loadedFaces).toBeGreaterThan(0);
      expect(result.detachedAccents).toEqual([]);
    });
  }
}
