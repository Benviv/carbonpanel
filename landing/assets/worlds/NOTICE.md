# Home landscape credits and licence

<!-- SPDX-License-Identifier: MPL-2.0 -->

The ten bundled Home views are rendered footage of six community Minecraft
worlds whose map files are published by [OvercastCommunity/CommunityMaps] under
[CC BY-SA 4.0]. The world builds are the licensed material.

The image files `design-system/landscapes/*.jpg` and `*.frames` are adaptations
of that world material and are distributed under [CC BY-SA 4.0]. This notice
document, `manifest.json`, the README and the Carbon Desktop source code remain
under MPL-2.0. The CC BY-SA grant applies only to those image files, not to the
notice text or the launcher code.

Every published view was rendered, edited, downscaled and re-encoded. The change
notice is: captured at 3840x2160 in Fabric 1.21.1, supersampled down to a
2560x1440 H.264 60 fps 1,440-frame loop, then reduced to the bundled 960x540
JPEG frame pack (240 frames at 10 fps, 24 s) with a cosine tail crossfade for a
seamless loop and a matching JPEG poster. ShareAlike therefore applies to these
image files: if you redistribute or adapt them, credit the creators, link the
licence, indicate your changes and license your adaptation under CC BY-SA 4.0.

## Worlds

| World | Recorded authors and contributors | Views | Source |
| --- | --- | --- | --- |
| Tuscany Hills | Zynnphony (XML by zzuf) | Tuscany Villas, Tuscany Vineyards | [ctf/tuscany_hills][tuscany] |
| Cherry City | minuyo and Alphaboy98yt (XML by Eliminate) | Cherry Blossom Plaza, Cherry Blossom Avenue | [ctf/cherry_city][cherry] |
| Kingdom | MCFilms and dennisbuilds | Kingdom North Keep, Kingdom Twilight Keep | [ctw/kingdom][kingdom] |
| Mistral Bay | Juiceswl (XML by _Pear) | Mistral Bay Canyon, Mistral Lagoon Overlook | [dtcm/mistral_bay][mistral] |
| Nordic Village | killtrixy, k6ren, and Tundren (XML by Javg_) | Nordic Fjord Harbor | [koth/nordic_village][nordic] |
| Hobbit Hill | Kurbi_ (with samschaap, Cazadorian, and Technodono) | Hobbit Hill Gorge | [dtcm/hobbit_hill][hobbit] |

## Preset rendering selections

The capture preset records the shader requested for each viewpoint. These are
preset selections, not a per-frame capture log, so they are not claimed as a
verified record of the rendered pixels. Photon v1.4, Complementary Unbound
r5.10, Euphoria Patches 1.11.2 and Bliss v2.1.2 all permit recorded output, so
the existing footage is used as-is.

| View | World | Preset shader selection |
| --- | --- | --- |
| Tuscany Villas | Tuscany Hills | Photon Shader v1.4 |
| Tuscany Vineyards | Tuscany Hills | Complementary Unbound r5.10 + Euphoria Patches 1.11.2 |
| Cherry Blossom Plaza | Cherry City | Complementary Unbound r5.10 + Euphoria Patches 1.11.2 |
| Cherry Blossom Avenue | Cherry City | Photon Shader v1.4 |
| Kingdom North Keep | Kingdom | Photon Shader v1.4 |
| Kingdom Twilight Keep | Kingdom | Complementary Unbound r5.10 + Euphoria Patches 1.11.2 |
| Mistral Bay Canyon | Mistral Bay | Complementary Unbound r5.10 + Euphoria Patches 1.11.2 |
| Mistral Lagoon Overlook | Mistral Bay | Photon Shader v1.4 |
| Nordic Fjord Harbor | Nordic Village | Photon Shader v1.4 |
| Hobbit Hill Gorge | Hobbit Hill | Complementary Unbound r5.10 + Euphoria Patches 1.11.2 (world default: Bliss v2.1.2) |

All views also used Fabric 1.21.1 with Sodium, Iris, Falling Leaves, Subtle
Effects, Particular and Better Leaves. Mistral Bay Canyon, Mistral Lagoon
Overlook and Nordic Fjord Harbor also used Wakes.

Hobbit Hill's world default is Bliss v2.1.2; the preset requested Complementary
Unbound and Euphoria Patches for the gorge viewpoint. The shader-transition log
for that viewpoint is not available, so both are credited as possible sources.
Bliss v2.1.2 permits screenshots and videos, including monetized videos, when
the shader pack is named in the accompanying description; this notice is that
description.

[Photon Shader v1.4][Photon] (SixthSurge) and [Complementary Unbound r5.10][Complementary]
(EminGT) permit recorded gameplay footage; [Euphoria Patches 1.11.2][Euphoria]
(SpacEagle17) is the patcher applied on top and is MPL-2.0. [Bliss v2.1.2][Bliss]
(X0nk) permits recorded screenshots and videos under the credit condition above.
[Subtle Effects][Subtle] (MincraftEinstein) permits video and stream use with
project credit; it is credited here, and its mod assets are not redistributed. No
shader pack or mod archive is included in this repository.

Minecraft is a trademark of Mojang Studios. Carbon Desktop is not affiliated
with or endorsed by Mojang or Microsoft.

[OvercastCommunity/CommunityMaps]: https://github.com/OvercastCommunity/CommunityMaps
[tuscany]: https://github.com/OvercastCommunity/CommunityMaps/tree/master/ctf/tuscany_hills
[cherry]: https://github.com/OvercastCommunity/CommunityMaps/tree/master/ctf/cherry_city
[kingdom]: https://github.com/OvercastCommunity/CommunityMaps/tree/master/ctw/kingdom
[mistral]: https://github.com/OvercastCommunity/CommunityMaps/tree/master/dtcm/mistral_bay
[nordic]: https://github.com/OvercastCommunity/CommunityMaps/tree/master/koth/nordic_village
[hobbit]: https://github.com/OvercastCommunity/CommunityMaps/tree/master/dtcm/hobbit_hill
[CC BY-SA 4.0]: https://creativecommons.org/licenses/by-sa/4.0/
[Photon]: https://modrinth.com/shader/photon-shader/version/BnGklH5y
[Complementary]: https://modrinth.com/shader/complementary-unbound/version/QJiYQisE
[Euphoria]: https://modrinth.com/mod/euphoria-patches/version/i5Yuafoq
[Bliss]: https://github.com/X0nk/Bliss-Shader/blob/release11/LICENSE.md
[Subtle]: https://github.com/MincraftEinstein/SubtleEffects
