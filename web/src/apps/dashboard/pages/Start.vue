<template>
  <section class="app-section start">
    <header>
      <h2>Give your agents one memory</h2>
      <p>Tell one agent something once, and the others know it too. It takes about three minutes.</p>
    </header>

    <div class="step-card" v-if="err">
      <span class="mark">!</span>
      <div class="step-body">
        <h3>Your memory could not be made</h3>
        <p>{{ err }}</p>
        <button class="btn secondary" type="button" @click="load">Try again</button>
      </div>
    </div>

    <template v-else-if="state?.url">
      <div class="step-card">
        <span class="mark done"><MIcon name="check" /></span>
        <div class="step-body">
          <h3>Your memory is ready</h3>
          <p v-if="state.hosted">
            It's called “{{ state.directory_name }}”, and memd keeps its files on this server. To keep them in your own
            Git repo instead, add it under <router-link to="/directories">Directories</router-link>.
          </p>
          <p v-else>It's called “{{ state.directory_name }}”, and its files are in your Git repo.</p>
        </div>
      </div>

      <div class="step-card">
        <span class="mark done" v-if="state.connected"><MIcon name="check" /></span>
        <span class="mark now" v-else>2</span>
        <div class="step-body">
          <div class="step-head">
            <h3>{{ state.connected ? "Your agent is connected" : "Connect your agent" }}</h3>
            <button v-if="state.connected" class="btn ghost" type="button" @click="another = !another">
              {{ another ? "Hide" : "Connect another" }}
            </button>
          </div>
          <template v-if="!state.connected || another">
            <div class="agents" role="group" aria-label="Your agent">
              <button
                v-for="a in agents"
                :key="a.name"
                type="button"
                :class="{ on: a === agent }"
                :aria-pressed="a === agent"
                @click="agent = a"
              >
                {{ a.name }}
              </button>
            </div>
            <div class="setup">
              <pre><code>{{ agent.text(withoutToken(url)) }}</code></pre>
              <button class="btn primary" type="button" @click="copy">Copy</button>
            </div>
            <p>{{ agent.how }}</p>
            <p v-if="agent.remote && !isPublic">
              {{ agent.name }} can't reach this memd, because it is open only on this computer. It needs a public https
              address.
            </p>
            <p class="quiet">The copied text has your own address in it. Keep it like a password.</p>
            <p class="waiting" v-if="!state.connected" role="status">
              <MIcon name="refresh-cw" class="spin" /> Waiting for {{ agent.name === "Another app" ? "it" : agent.name }} to connect…
            </p>
          </template>
        </div>
      </div>

      <div class="step-card">
        <span class="mark done" v-if="state.saved"><MIcon name="check" /></span>
        <span class="mark" :class="{ now: state.connected }" v-else>3</span>
        <div class="step-body" v-if="state.saved">
          <h3>Saved</h3>
          <blockquote v-if="state.saved.text">{{ state.saved.text }}</blockquote>
          <p>
            In <code>{{ state.saved.path }}</code>. Every agent you connect can read it now.
          </p>
          <router-link class="btn primary" :to="`/directories/${state.directory_id}`">Open your memory</router-link>
        </div>
        <div class="step-body" v-else>
          <h3>Try it</h3>
          <p>Say to your agent: “Remember in memd that I like short answers.” It will show up here.</p>
        </div>
      </div>

      <p class="others">
        Also from debkosh: <a :href="termulaaURL">termulaa</a>, your terminals from anywhere, and
        <a :href="synckoshURL">synckosh</a>, private sync for your apps. Neither is needed for memd.
      </p>
    </template>
  </section>
</template>

<script setup lang="ts">
// The first page a new user sees: their memory, made for them; an agent to
// connect; and something to try. It follows along until something is saved.
import { computed, onBeforeUnmount, onMounted, ref, shallowRef } from "vue";
import { ApiError } from "@/shared/api";
import { toast } from "@/shared/bus";
import MIcon from "@/shared/components/MIcon.vue";
import { copyToClipboard } from "@/shared/utils";
import { agents, withoutToken } from "../components/agentSetup";
import { publicURL } from "../components/connUrls";
import { synckoshURL, termulaaURL } from "../elsewhere";
import { useStart } from "../start";

const { state, make, refresh, finished } = useStart();
const err = ref("");
const agent = shallowRef(agents[0]);
const another = ref(false);
const url = computed(() => publicURL(state.value?.url || ""));
const isPublic = window.location.protocol === "https:";

async function load(): Promise<void> {
  err.value = "";
  try {
    await make();
  } catch (e) {
    err.value = e instanceof ApiError ? e.message : "memd did not answer.";
  }
}

async function copy(): Promise<void> {
  const ok = await copyToClipboard(agent.value.text(url.value));
  toast(ok ? "Copied" : "Copy failed", ok ? "success" : "error");
}

const timer = window.setInterval(() => {
  if (document.hidden || !state.value?.url || finished(state.value)) return;
  void refresh().catch(() => {});
}, 3000);
onMounted(load);
onBeforeUnmount(() => window.clearInterval(timer));
</script>

<style scoped>
.start {
  gap: 14px;
  max-width: 820px;
}
header {
  margin-bottom: 6px;
}
h2 {
  font-size: 25px;
  font-weight: 680;
  line-height: 1.2;
  letter-spacing: -0.01em;
}
h3 {
  font-size: 15.5px;
  font-weight: 650;
  line-height: 26px;
}
p {
  color: var(--fg-2);
  line-height: 1.5;
}
header p {
  margin-top: 6px;
}
p a {
  color: var(--fg-1);
  text-decoration: underline;
  text-underline-offset: 2px;
}
.step-card {
  display: flex;
  gap: 14px;
  padding: 18px;
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
}
.mark {
  display: grid;
  flex: none;
  place-items: center;
  width: 28px;
  height: 28px;
  color: var(--fg-2);
  font-size: 13px;
  font-weight: 650;
  border: 2px solid var(--border-strong);
  border-radius: 50%;
}
.mark.now {
  color: var(--bg);
  background: var(--ink);
  border-color: var(--ink);
}
.mark.done {
  color: #fff;
  background: #15803d;
  border-color: #15803d;
}
.step-body {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 10px;
  align-items: flex-start;
  min-width: 0;
}
.step-body > h3 + p {
  margin-top: -6px;
}
.step-head {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 12px;
  align-items: center;
  justify-content: space-between;
  width: 100%;
}
.agents {
  display: flex;
  flex-wrap: wrap;
  gap: 7px;
}
.agents button {
  min-height: 34px;
  padding: 0 13px;
  color: var(--fg-2);
  font-size: 13px;
  font-weight: 600;
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-pill);
}
.agents button.on {
  color: var(--bg);
  background: var(--ink);
  border-color: var(--ink);
}
.setup {
  display: flex;
  gap: 10px;
  align-items: flex-start;
  width: 100%;
}
pre {
  flex: 1;
  min-width: 0;
  padding: 10px 12px;
  font-family: var(--font-mono);
  font-size: 12.5px;
  line-height: 1.5;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
}
code {
  font-family: var(--font-mono);
  font-size: 12.5px;
}
.quiet {
  font-size: 13px;
}
.waiting {
  display: flex;
  gap: 8px;
  align-items: center;
  color: var(--fg-1);
}
blockquote {
  width: 100%;
  padding: 2px 0 2px 12px;
  color: var(--fg-1);
  font-size: 16px;
  border-left: 3px solid #15803d;
  overflow-wrap: anywhere;
}
.others {
  margin-top: 6px;
}
@media (max-width: 560px) {
  .step-card {
    gap: 11px;
    padding: 15px 13px;
  }
  .setup {
    flex-direction: column;
  }
  .setup pre,
  .setup .btn {
    width: 100%;
  }
  .setup .btn {
    justify-content: center;
    min-height: 42px;
  }
  .agents button {
    min-height: 38px;
  }
}
</style>
