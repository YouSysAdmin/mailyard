<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRoute } from 'vue-router'
import { authApi } from '../../api/auth'
import { apiErrorMessage } from '../../api/client'
import AuthPage from '../../components/AuthPage.vue'
import FormField from '../../components/FormField.vue'

const route = useRoute()

const token = computed(() => (route.query.token as string | undefined) ?? '')
const password = ref('')
const loading = ref(false)
const confirmed = ref(false)
const error = ref('')

// The link proves the mailbox, and the password proves this is the
// person who registered. Somebody else may have registered the address
// first, so confirming takes both, and a mailbox owner who never chose
// a password confirms through a password reset instead.
async function submit() {
  if (!token.value || !password.value) return
  loading.value = true
  error.value = ''
  try {
    await authApi.verifyEmail(token.value, password.value)
    confirmed.value = true
  } catch (e) {
    error.value = apiErrorMessage(e, 'This verification link is invalid or has expired')
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <AuthPage title="Confirm your email">
    <div v-if="error" class="alert alert-danger">{{ error }}</div>

    <template v-if="confirmed">
      <div class="alert alert-success">Your email address is confirmed.</div>
      <router-link class="btn btn-primary btn-block" to="/login">Go to sign in</router-link>
    </template>

    <template v-else-if="!token">
      <p class="auth-note">
        This link is missing its token. Open the most recent message from your mailbox.
      </p>
      <router-link class="btn btn-primary btn-block" to="/login">Go to sign in</router-link>
    </template>

    <form class="auth-form" v-else @submit.prevent="submit">
      <p class="auth-note">Enter the password you chose when you registered.</p>
      <FormField label="Password" for="password">
        <input
          id="password"
          v-model="password"
          type="password"
          class="form-input"
          autocomplete="current-password"
          required
        />
      </FormField>
      <button class="btn btn-primary btn-block" type="submit" :disabled="loading || !password">
        {{ loading ? 'Confirming...' : 'Confirm email' }}
      </button>
      <p class="auth-aside">
        Did not register, or forgot the password?
        <router-link to="/forgot-password">Reset it</router-link>, which also confirms the address.
      </p>
    </form>
  </AuthPage>
</template>
