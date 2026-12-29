// The page's own typefaces. They come from this server like every other file, and are handed to the browser as data,
// because the content security policy lets no style sheet load a font. Without them the system's fonts are used.
const faces = [["Geist", "fonts/geist.woff2"], ["GeistMono", "fonts/geist-mono.woff2"], ["GeistPixel", "fonts/geist-pixel.woff2"]];

const load = async ([family, file]) => {
  const res = await fetch(file);
  if (res.ok) document.fonts.add(await new FontFace(family, await res.arrayBuffer(), { weight: "100 900" }).load());
};

/** Waits a moment, so that text does not change its shape on screen, but never holds the page up. */
export const fonts = () => Promise.race([Promise.allSettled(faces.map(load)), new Promise((r) => setTimeout(r, 400))]);
