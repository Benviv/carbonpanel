// SPDX-License-Identifier: MPL-2.0
const menu = document.querySelector(".menu-toggle");
const navigation = document.querySelector("#navigation");
const header = document.querySelector(".header");
const navScrim = document.querySelector("[data-nav-scrim]");

// Only the fixture server island emits this event. The artwork mirrors its
// completed state; text in the real control remains the status indicator.
document.addEventListener("carbon-demo-server-state", (event) => {
  if (event.target?.dataset?.fragment !== "server") return;
  const world = document.querySelector("[data-world-state]");
  if (world)
    world.dataset.worldState = event.detail.running ? "running" : "stopped";
});

// Hero Community World Backdrop Carousel (line-based indicators)
const heroCarousel = document.querySelector("[data-hero-carousel]");
if (heroCarousel) {
  const carouselBar = heroCarousel.querySelector(".hero-carousel-lines");
  const slides = Array.from(heroCarousel.querySelectorAll(".hero-slide"));
  const buttons = Array.from(heroCarousel.querySelectorAll("[data-hero-slide]"));
  const pauseButton = heroCarousel.querySelector("[data-hero-pause]");
  const creditEl = heroCarousel.querySelector("[data-hero-credit]");
  const reduceMotion = matchMedia("(prefers-reduced-motion: reduce)");
  const slideDuration = 12_000;
  heroCarousel.style.setProperty("--hero-slide-duration", `${slideDuration}ms`);
  let activeIndex = 0;
  let timer = 0;
  let barHovered = false;
  let barFocused = false;
  let userPaused = false;
  let selection = 0;
  const autoPaused = () =>
    userPaused || barHovered || barFocused || reduceMotion.matches || document.hidden;

  const imageLoads = new WeakMap();
  const hydrateSlide = (img) => {
    if (!img) return Promise.resolve();
    if (imageLoads.has(img)) return imageLoads.get(img);
    if (img.dataset.srcset) img.srcset = img.dataset.srcset;
    if (img.dataset.src) img.src = img.dataset.src;
    if (img.complete) return Promise.resolve();
    const loaded = new Promise((resolve) => {
      img.addEventListener("load", resolve, { once: true });
      img.addEventListener("error", resolve, { once: true });
    });
    imageLoads.set(img, loaded);
    return loaded;
  };

  const warmSlides = () => {
    slides.forEach((img, idx) => {
      if (idx > 0) void hydrateSlide(img);
    });
  };

  const setSlide = async (index, { automatic = false } = {}) => {
    const request = ++selection;
    clearTimeout(timer);
    const nextIndex = ((index % slides.length) + slides.length) % slides.length;
    const nextImg = slides[nextIndex];
    if (nextImg) await hydrateSlide(nextImg);
    if (request !== selection || (automatic && autoPaused())) return;
    activeIndex = nextIndex;
    slides.forEach((img, i) => {
      img.classList.toggle("is-active", i === activeIndex);
    });
    buttons.forEach((btn, i) => {
      const isCurrent = i === activeIndex;
      btn.setAttribute("aria-pressed", String(isCurrent));
      if (isCurrent) {
        const fill = btn.querySelector(".hero-line-fill");
        if (fill) {
          fill.style.animation = "none";
          void fill.offsetWidth;
          fill.style.animation = "";
        }
      }
    });
    if (creditEl) {
      creditEl.textContent = slides[activeIndex]?.dataset.slideCredit || "";
    }
    scheduleNext();
  };

  const stopAuto = () => {
    clearTimeout(timer);
    timer = 0;
    heroCarousel.dataset.carouselAuto = "paused";
  };

  const scheduleNext = () => {
    clearTimeout(timer);
    if (autoPaused()) {
      heroCarousel.dataset.carouselAuto = "paused";
      return;
    }
    heroCarousel.dataset.carouselAuto = "running";
    timer = setTimeout(() => void setSlide(activeIndex + 1, { automatic: true }), slideDuration);
  };

  buttons.forEach((btn) => {
    btn.addEventListener("click", () => {
      void setSlide(Number(btn.dataset.heroSlide));
    });
    btn.addEventListener("keydown", (e) => {
      const focusedIndex = Number(btn.dataset.heroSlide);
      if (e.key === "ArrowRight") {
        e.preventDefault();
        const next = (focusedIndex + 1) % slides.length;
        void setSlide(next);
        buttons[next]?.focus();
      } else if (e.key === "ArrowLeft") {
        e.preventDefault();
        const prev = (focusedIndex - 1 + slides.length) % slides.length;
        void setSlide(prev);
        buttons[prev]?.focus();
      }
    });
  });

  if (carouselBar) {
    carouselBar.addEventListener("pointerenter", (e) => {
      if (e.pointerType !== "mouse") return;
      barHovered = true;
      stopAuto();
    });
    carouselBar.addEventListener("pointerleave", (e) => {
      if (e.pointerType !== "mouse") return;
      barHovered = false;
      scheduleNext();
    });
    carouselBar.addEventListener("focusin", (e) => {
      if (e.target instanceof Element && e.target.matches(":focus-visible")) {
        barFocused = true;
        stopAuto();
      }
    });
    carouselBar.addEventListener("focusout", (e) => {
      if (!carouselBar.contains(e.relatedTarget)) {
        barFocused = false;
        scheduleNext();
      }
    });
  }

  const syncPauseButton = () => {
    if (!pauseButton) return;
    pauseButton.hidden = reduceMotion.matches;
    pauseButton.textContent = userPaused ? "Play scenery" : "Pause scenery";
  };

  pauseButton?.addEventListener("click", () => {
    userPaused = !userPaused;
    syncPauseButton();
    scheduleNext();
  });
  syncPauseButton();

  document.addEventListener("visibilitychange", () => {
    if (document.hidden) stopAuto();
    else scheduleNext();
  });
  reduceMotion.addEventListener("change", () => {
    syncPauseButton();
    if (reduceMotion.matches) stopAuto();
    else scheduleNext();
  });

  if ("requestIdleCallback" in window) {
    requestIdleCallback(warmSlides, { timeout: 2500 });
  } else {
    setTimeout(warmSlides, 1800);
  }
  scheduleNext();
}

// Formatted CC BY-SA 4.0 World Attribution Dialog
const creditDialog = document.querySelector("[data-world-credit-dialog]");
const creditOpen = document.querySelector("[data-hero-credit-open]");
const creditClose = document.querySelector("[data-world-credit-close]");
if (creditDialog && creditOpen) {
  let creditReturnFocus = null;
  const openCredit = () => {
    creditReturnFocus = document.activeElement;
    document.documentElement.style.overflow = "hidden";
    creditDialog.showModal();
    creditClose?.focus();
  };
  const closeCredit = () => {
    if (creditDialog.open) creditDialog.close();
  };
  creditOpen.addEventListener("click", openCredit);
  creditClose?.addEventListener("click", closeCredit);
  creditDialog.addEventListener("click", (e) => {
    if (e.target === creditDialog) closeCredit();
  });
  creditDialog.addEventListener("close", () => {
    document.documentElement.style.overflow = "";
    if (creditReturnFocus instanceof HTMLElement) creditReturnFocus.focus();
  });
}

// Each isolated fixture owns its own decorative signal. Payloads carry only
// allowlisted presentation states; they never drive another demo's data.
for (const [name, selector, phases] of [
  ["studio", ".studio-section", ["idle", "curating", "ready"]],
  ["staging", ".staging-section", ["review", "staged", "applying", "applied"]],
]) {
  document.addEventListener(`carbon-demo-${name}-state`, (event) => {
    if (event.target?.dataset?.fragment !== name) return;
    if (!phases.includes(event.detail?.phase)) return;
    const section = document.querySelector(selector);
    if (section) section.dataset.demoPhase = event.detail.phase;
  });
}

function syncHeaderState() {
  if (!header) return;
  header.classList.toggle("is-scrolled", window.scrollY > 24);
}

syncHeaderState();
window.addEventListener("scroll", syncHeaderState, { passive: true });

function closeMenu(restoreFocus = false) {
  navigation?.classList.remove("is-open");
  header?.classList.remove("is-menu-open");
  if (navScrim) navScrim.hidden = true;
  menu?.setAttribute("aria-expanded", "false");
  menu?.setAttribute("aria-label", "Open menu");
  if (restoreFocus) menu?.focus();
}

menu?.addEventListener("click", () => {
  const expanded = menu.getAttribute("aria-expanded") === "true";
  const next = !expanded;
  navigation?.classList.toggle("is-open", next);
  header?.classList.toggle("is-menu-open", next);
  if (navScrim) navScrim.hidden = !next;
  menu.setAttribute("aria-expanded", String(next));
  menu.setAttribute("aria-label", expanded ? "Open menu" : "Close menu");
});

navScrim?.addEventListener("click", () => closeMenu());
document.addEventListener("pointerdown", (event) => {
  if (
    menu?.getAttribute("aria-expanded") === "true" &&
    header &&
    !header.contains(event.target)
  ) {
    closeMenu();
  }
});

navigation
  ?.querySelectorAll("a")
  .forEach((link) => link.addEventListener("click", () => closeMenu()));

document.addEventListener("keydown", (event) => {
  if (event.key === "Escape" && menu?.getAttribute("aria-expanded") === "true")
    closeMenu(true);
});

matchMedia("(min-width: 1041px)").addEventListener("change", (event) => {
  if (event.matches) closeMenu();
});

let copyResetTimer;
document
  .querySelector("[data-copy]")
  ?.addEventListener("click", async (event) => {
    const button = event.currentTarget;
    const source = document.getElementById(button.dataset.copy);
    const status = document.querySelector(".copy-status");
    try {
      await navigator.clipboard.writeText(source.textContent.trim());
      button.textContent = "Copied";
      status.textContent = "Install commands copied.";
      clearTimeout(copyResetTimer);
      copyResetTimer = setTimeout(() => {
        button.textContent = "Copy";
      }, 2000);
    } catch {
      status.textContent = "Select the command to copy it manually.";
    }
  });

// Interactive Sleep & Wake simulator
const sleepSim = document.querySelector("[data-sleep-sim]");
if (sleepSim) {
  const badge = sleepSim.querySelector("[data-sleep-badge]");
  const ram = sleepSim.querySelector("[data-sleep-ram]");
  const bar = sleepSim.querySelector("[data-sleep-bar]");
  const log = sleepSim.querySelector("[data-sleep-log]");
  const wakeBtn = sleepSim.querySelector("[data-sleep-wake]");
  const resetBtn = sleepSim.querySelector("[data-sleep-reset]");
  const modeBtns = sleepSim.querySelectorAll("[data-sleep-mode]");
  let sleepTimers = [];

  const clearSleepTimers = () => {
    sleepTimers.forEach(clearTimeout);
    sleepTimers = [];
  };

  const renderSleepIdle = (mode) => {
    clearSleepTimers();
    sleepSim.dataset.mode = mode;
    sleepSim.dataset.state = "asleep";
    modeBtns.forEach((btn) =>
      btn.setAttribute("aria-pressed", String(btn.dataset.sleepMode === mode))
    );
    wakeBtn.disabled = false;
    wakeBtn.textContent = "Simulate player join";
    resetBtn.hidden = true;
    if (mode === "deep") {
      badge.textContent = "Deep sleep";
      ram.textContent = "0.0 / 4.0 GiB";
      bar.style.width = "0%";
      log.textContent =
        "Container stopped · proxy listening for player connections.";
    } else {
      badge.textContent = "Frozen";
      ram.textContent = "2.4 / 4.0 GiB";
      bar.style.width = "60%";
      log.textContent = "CPU paused · JVM memory retained for fast resume.";
    }
  };

  modeBtns.forEach((btn) =>
    btn.addEventListener("click", () => renderSleepIdle(btn.dataset.sleepMode))
  );

  wakeBtn.addEventListener("click", () => {
    if (sleepSim.dataset.state !== "asleep") return;
    clearSleepTimers();
    const isDeep = sleepSim.dataset.mode === "deep";
    sleepSim.dataset.state = "waking";
    wakeBtn.disabled = true;
    wakeBtn.textContent = "Waking world…";
    badge.textContent = "Waking";
    log.textContent = "Proxy intercepted join → survival.example.com";

    if (isDeep) {
      sleepTimers.push(
        setTimeout(() => {
          ram.textContent = "1.4 / 4.0 GiB";
          bar.style.width = "35%";
          log.textContent = "Starting container and loading Overworld chunks…";
        }, 420)
      );
      sleepTimers.push(
        setTimeout(() => {
          sleepSim.dataset.state = "awake";
          badge.textContent = "Running";
          ram.textContent = "2.4 / 4.0 GiB";
          bar.style.width = "60%";
          log.textContent = "Online · 1 / 20 players connected (cold wake).";
          wakeBtn.textContent = "World online";
          resetBtn.hidden = false;
        }, 1250)
      );
    } else {
      sleepTimers.push(
        setTimeout(() => {
          sleepSim.dataset.state = "awake";
          badge.textContent = "Running";
          ram.textContent = "2.4 / 4.0 GiB";
          bar.style.width = "60%";
          log.textContent = "Online · 1 / 20 players connected (instant thaw).";
          wakeBtn.textContent = "World online";
          resetBtn.hidden = false;
        }, 480)
      );
    }
  });

  resetBtn.addEventListener("click", () =>
    renderSleepIdle(sleepSim.dataset.mode)
  );
}

// Interactive Topology node route selector
const topology = document.querySelector(".topology");
const nodeButtons = document.querySelectorAll("[data-topology-node]");
const topologyToggleBtns = document.querySelectorAll("[data-topology-toggle]");
const topologyHost = document.querySelector("[data-topology-host]");
const topologyStatus = document.querySelector("[data-topology-status]");

if (topology && nodeButtons.length) {
  const routes = {
    local: {
      host: "survival.example.com",
      detail: "Local Docker node (same host)",
    },
    remote: {
      host: "modded.example.com",
      detail: "Remote Docker node (compatible host)",
    },
  };

  const selectRoute = (target) => {
    const route = routes[target];
    if (!route) return;
    topology.dataset.activeRoute = target;
    nodeButtons.forEach((other) => {
      const active = other.dataset.topologyNode === target;
      other.classList.toggle("is-selected", active);
      other.setAttribute("aria-pressed", String(active));
    });
    if (topologyHost) topologyHost.textContent = route.host;
    if (topologyStatus) {
      topologyStatus.innerHTML = `Active route: <code>${route.host}</code> → Carbon Panel TCP proxy → ${route.detail}`;
    }
  };

  nodeButtons.forEach((btn) => {
    btn.addEventListener("click", () => selectRoute(btn.dataset.topologyNode));
  });

  topologyToggleBtns.forEach((btn) => {
    btn.addEventListener("click", () => {
      const next =
        topology.dataset.activeRoute === "local" ? "remote" : "local";
      selectRoute(next);
    });
  });
}

// Subtle, damped ambient sheen on fine-pointer cards
if (
  matchMedia("(pointer: fine)").matches &&
  matchMedia("(prefers-reduced-motion: no-preference)").matches
) {
  for (const card of document.querySelectorAll(
    ".topology-card, .source-command"
  )) {
    let curX = 0;
    let curY = 0;
    let targetX = 0;
    let targetY = 0;
    let initialized = false;
    let rafId = 0;

    const tick = () => {
      curX += (targetX - curX) * 0.08;
      curY += (targetY - curY) * 0.08;
      card.style.setProperty("--mx", `${curX.toFixed(1)}px`);
      card.style.setProperty("--my", `${curY.toFixed(1)}px`);
      if (Math.abs(targetX - curX) > 0.4 || Math.abs(targetY - curY) > 0.4) {
        rafId = requestAnimationFrame(tick);
      } else {
        rafId = 0;
      }
    };

    card.addEventListener(
      "pointermove",
      (event) => {
        if (event.pointerType !== "mouse") return;
        const rect = card.getBoundingClientRect();
        const cx = rect.width * 0.5;
        const cy = rect.height * 0.5;
        // Dampen travel toward the card center so the sheen drifts lazily.
        targetX = cx + (event.clientX - rect.left - cx) * 0.55;
        targetY = cy + (event.clientY - rect.top - cy) * 0.55;
        if (!initialized) {
          curX = targetX;
          curY = targetY;
          initialized = true;
        }
        if (!rafId) rafId = requestAnimationFrame(tick);
      },
      { passive: true }
    );
  }
}

// Craft specimen: live variable-font weight scrub, redline toggle & copyable swatches
const specimen = document.querySelector("[data-craft-specimen]");
if (specimen) {
  const stage = specimen.querySelector("[data-specimen-stage]");
  const metrics = specimen.querySelector("[data-specimen-metrics]");
  const info = specimen.querySelector("[data-swatch-info]");
  const status = specimen.querySelector("[data-swatch-status]");
  const swatches = specimen.querySelectorAll("[data-swatch-hex]");
  const allowMotion = matchMedia("(prefers-reduced-motion: no-preference)");
  let swatchTimer;

  const setWeight = (wght) => {
    specimen.style.setProperty("--specimen-wght", String(wght));
    specimen.style.setProperty(
      "--specimen-mono-wght",
      String(Math.min(700, Math.max(300, Math.round(wght * 0.9))))
    );
    if (metrics) metrics.textContent = `WGHT ${wght} · -0.06EM`;
  };

  const presetWeights = [400, 250, 600, 750];
  let presetIndex = 0;

  if (stage) {
    stage.addEventListener("pointermove", (event) => {
      if (event.pointerType !== "mouse" || !allowMotion.matches) return;
      const rect = stage.getBoundingClientRect();
      const ratio = Math.min(
        1,
        Math.max(0, (event.clientX - rect.left) / rect.width)
      );
      const wght = Math.round((250 + ratio * 500) / 5) * 5;
      setWeight(wght);
    });

    stage.addEventListener("pointerleave", (event) => {
      if (event.pointerType !== "mouse") return;
      if (!specimen.classList.contains("is-inspecting")) setWeight(400);
    });

    const cycleInspect = () => {
      presetIndex = (presetIndex + 1) % presetWeights.length;
      const nextWeight = presetWeights[presetIndex];
      const inspecting = presetIndex !== 0;
      specimen.classList.toggle("is-inspecting", inspecting);
      stage.setAttribute("aria-pressed", String(inspecting));
      setWeight(nextWeight);
    };

    stage.addEventListener("click", cycleInspect);
    stage.addEventListener("keydown", (event) => {
      if (event.key === "Enter" || event.key === " ") {
        event.preventDefault();
        cycleInspect();
      }
    });
  }

  swatches.forEach((btn) => {
    const label = `${btn.dataset.swatchName} · ${btn.dataset.swatchHex}`;
    const show = () => {
      if (info) info.textContent = label;
    };
    const resetInfo = () => {
      if (info) info.textContent = "SURFACE → ACCENT";
    };
    btn.addEventListener("mouseenter", show);
    btn.addEventListener("focus", show);
    btn.addEventListener("mouseleave", resetInfo);
    btn.addEventListener("blur", resetInfo);
    btn.addEventListener("click", async () => {
      const hex = btn.dataset.swatchHex;
      if (!status) return;
      try {
        await navigator.clipboard.writeText(hex);
        status.textContent = `COPIED ${hex}`;
        status.classList.add("is-copied");
      } catch {
        status.textContent = hex;
      }
      clearTimeout(swatchTimer);
      swatchTimer = setTimeout(() => {
        status.textContent = "FORM + FUNCTION";
        status.classList.remove("is-copied");
      }, 1600);
    });
  });
}

// FAQ Expand/Collapse All toggle synced with individual <details>
const faqList = document.querySelector("[data-faq-list]");
const faqToggleAll = document.querySelector("[data-faq-toggle-all]");
if (faqList && faqToggleAll) {
  const items = [...faqList.querySelectorAll("details")];
  const syncToggle = () => {
    const allOpen = items.every((item) => item.open);
    faqToggleAll.setAttribute("aria-expanded", String(allOpen));
    faqToggleAll.textContent = allOpen ? "Collapse all" : "Expand all";
  };

  faqToggleAll.addEventListener("click", () => {
    const expand = faqToggleAll.getAttribute("aria-expanded") !== "true";
    items.forEach((item) => {
      item.open = expand;
    });
    syncToggle();
  });

  items.forEach((item) => item.addEventListener("toggle", syncToggle));
  syncToggle();
}
