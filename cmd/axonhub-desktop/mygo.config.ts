import { readFileSync } from "node:fs";

// Use the same tag as the embedded server. Installers are uploaded by
// Actions to this fork's draft. No external update feed is configured.
const version = readFileSync("../../internal/build/VERSION", "utf8").trim().replace(/^v/, "");

export default {
  name: "AxonHub",
  slug: "axonhub-desktop",
  identifier: "com.startrai1.axonhub.desktop",
  version,
  main: ".",
  out: "../../build",
  icon: "resources/icon.png",
  // Catalogs in locales/: en.json is the source, zh-Hans.json the translation.
  // `mygo generate` writes locales/catalog_gen.go, and the app's languages
  // are those files.
  i18n: {
    dir: "locales",
    source: "en",
  },
};
