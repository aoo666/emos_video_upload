import { computed, ref } from 'vue'
import { useLocalStorage } from '@vueuse/core'
import { defineStore } from 'pinia'

export const useSignStore = defineStore('sign', () => {
  const username = useLocalStorage<string | null>('emos_username', null)
  // Remove the plaintext credential stored by older versions; sessions now
  // live in an HttpOnly cookie the page cannot read.
  localStorage.removeItem('emos_authorization')
  const authEnabled = ref(true)
  const authenticated = ref(false)
  const fileStorages = ref<string[]>([])

  const isSignedIn = computed(() => !authEnabled.value || authenticated.value)

  function setSession(nextUsername: string) {
    username.value = nextUsername.trim()
  }

  function setAuthState(enabled: boolean, isAuthenticated: boolean) {
    authEnabled.value = enabled
    authenticated.value = isAuthenticated
  }

  function setFileStorages(nextFileStorages: string[]) {
    fileStorages.value = [...nextFileStorages]
  }

  function signOut() {
    username.value = null
    authenticated.value = false
  }

  return {
    username,
    authEnabled,
    authenticated,
    fileStorages,
    isSignedIn,
    setSession,
    setAuthState,
    setFileStorages,
    signOut,
  }
})

export default useSignStore
