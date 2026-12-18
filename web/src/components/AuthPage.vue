<script setup lang="ts">
// The signed-out shell: one card on an empty page, the logo on its left
// half and, on the right, a heading above whatever the page is asking
// for. On a narrow screen the logo sits on top.
//
// ONE component for sign in, register, forgot, reset and confirm, so the
// logo is one size on all of them and its size lives here and nowhere
// else. It is the colour logo, the only place the console shows it: its
// gradient reads on both themes, so it is an image and takes no colour
// from the page.
import logoUrl from '../assets/brand-logo-color.svg'

defineProps<{ title: string }>()
</script>

<template>
  <div class="page">
    <div class="card sheet">
      <div class="brand">
        <img class="logo" :src="logoUrl" alt="Mailyard" width="460" height="128" />
      </div>

      <div class="body">
        <h1>{{ title }}</h1>

        <slot />
      </div>
    </div>
  </div>
</template>

<style scoped>
/* The whole viewport, because there is no console around this yet -
   no rail, no bar, nothing to sit inside. */
.page {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 100vh;
  padding: 24px;
  background: var(--bg-secondary);
}

/* Two halves side by side. The padding is each half's own, so the
   brand side's tint runs to the card's edge. */
.sheet {
  display: flex;
  width: 100%;
  max-width: 720px;
  padding: 0;
  overflow: hidden;
}

.brand {
  display: flex;
  flex: 0 0 44%;
  align-items: center;
  justify-content: center;
  padding: 40px 32px;
  background: var(--bg-secondary);
  border-right: 1px solid var(--border-primary);
}

/* The width alone, the height follows the drawing's own ratio. */
.logo {
  width: 100%;
  max-width: 240px;
  height: auto;
}

/* The fields keep the width they had in the narrow card: two of them
   in a wide column read as a page that lost its content. */
.body {
  flex: 1;
  min-width: 0;
  padding: 40px 32px;
}

.body h1 {
  margin-bottom: 20px;
  color: var(--text-primary);
  font-size: 18px;
  font-weight: 600;
}

@media (max-width: 640px) {
  .sheet {
    flex-direction: column;
    max-width: 380px;
  }

  .brand {
    flex: 0 0 auto;
    padding: 24px 32px;
    border-right: 0;
    border-bottom: 1px solid var(--border-primary);
  }

  .logo {
    max-width: 180px;
  }

  .body {
    padding: 24px 32px 32px;
  }
}
</style>
